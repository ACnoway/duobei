package agent

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ACnoway/duobei/internal/platform"
)

var (
	ErrLeaseInvalidatedBySleep   = errors.New("lease invalidated by system sleep or network switch; reconcile required before writing")
	ErrDirectoryGrantRevoked     = errors.New("desktop directory permission revoked")
	ErrUnconfirmedOpLockHeld     = errors.New("unconfirmed operation must keep repository lock held until verified")
)

const (
	TrayIdle              = "idle"
	TrayRunning           = "running"
	TraySleeping          = "sleeping"
	TrayNetworkChanged    = "network_changed"
	TrayPermissionRevoked = "permission_revoked"
	TrayOffline           = "offline"
)

const (
	ReconcileSkipDuplicate         = "skip_duplicate"
	ReconcileHoldLockPendingVerify = "hold_lock_pending_verify"
	ReconcileSafeResume            = "safe_resume"
)

type LocalAttemptJournal struct {
	AttemptID      string `json:"attemptId"`
	BatchID        string `json:"batchId"`
	RepoID         string `json:"repoId"`
	LeaseEpoch     int    `json:"leaseEpoch"`
	SleepEpoch     int    `json:"sleepEpoch"`
	State          string `json:"state"` // in_flight | completed_unacked | confirmed
	ProducedID     string `json:"producedId,omitempty"`
	LockHeld       bool   `json:"lockHeld"`
	LastUpdatedMs  int64  `json:"lastUpdatedMs"`
}

type ServerAttemptFact struct {
	AttemptID        string `json:"attemptId"`
	BatchID          string `json:"batchId"`
	ReplicaExists    bool   `json:"replicaExists"`
	ReplicaID        string `json:"replicaId,omitempty"`
	ServerState      string `json:"serverState"` // running | succeeded | unknown | failed
}

type ReconcileDecision struct {
	AttemptID    string `json:"attemptId"`
	BatchID      string `json:"batchId"`
	Action       string `json:"action"` // skip_duplicate | hold_lock_pending_verify | safe_resume
	ReleaseLock  bool   `json:"releaseLock"`
	DuplicateSuppressed bool `json:"duplicateSuppressed"`
	Reason       string `json:"reason"`
}

type TraySnapshot struct {
	Platform          string                    `json:"platform"`
	ServiceMode       string                    `json:"serviceMode"`
	TrayState         string                    `json:"trayState"`
	SleepEpoch        int                       `json:"sleepEpoch"`
	NetworkGen        int                       `json:"networkGen"`
	PendingReconcile  bool                      `json:"pendingReconcile"`
	ActiveAttempts    int                       `json:"activeAttempts"`
	RevokedPaths      []string                  `json:"revokedPaths"`
	Permissions       []platform.PathPermission `json:"permissions,omitempty"`
	LastSleepAt       *int64                    `json:"lastSleepAt,omitempty"`
	LastWakeAt        *int64                    `json:"lastWakeAt,omitempty"`
	LastReconciledAt  *int64                    `json:"lastReconciledAt,omitempty"`
}

// DesktopController manages desktop Agent sleep/wake cycles, network switches, directory permission
// diagnostics (Windows ACL / macOS TCC), tray status, and post-wake journal reconciliation.
type DesktopController struct {
	mu               sync.Mutex
	adapter          platform.Adapter
	serviceMode      string
	trayState        string
	sleepEpoch       int
	networkGen       int
	pendingReconcile bool
	lastSleepAt      *int64
	lastWakeAt       *int64
	lastReconciledAt *int64
	revokedPaths     []string
	journal          map[string]*LocalAttemptJournal
}

func NewDesktopController(targetOS string) (*DesktopController, error) {
	ad, err := platform.ForOS(targetOS)
	if err != nil {
		return nil, err
	}
	svc := ad.ServiceSpec("duobei", "/var/lib/duobei")
	return &DesktopController{
		adapter:     ad,
		serviceMode: svc.Mode,
		trayState:   TrayIdle,
		journal:     make(map[string]*LocalAttemptJournal),
	}, nil
}

// RecordAttemptStart records an active write attempt pinned to the current sleepEpoch.
func (c *DesktopController) RecordAttemptStart(attemptID, batchID, repoID string, leaseEpoch int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.journal[attemptID] = &LocalAttemptJournal{
		AttemptID:     attemptID,
		BatchID:       batchID,
		RepoID:        repoID,
		LeaseEpoch:    leaseEpoch,
		SleepEpoch:    c.sleepEpoch,
		State:         "in_flight",
		LockHeld:      true,
		LastUpdatedMs: time.Now().UnixMilli(),
	}
	c.trayState = TrayRunning
}

// MarkAttemptCompletedLocal records that the local engine produced a replica before control-plane ack arrived.
func (c *DesktopController) MarkAttemptCompletedLocal(attemptID, producedID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if j, ok := c.journal[attemptID]; ok {
		j.State = "completed_unacked"
		j.ProducedID = producedID
		j.LastUpdatedMs = time.Now().UnixMilli()
	}
}

// OnSystemSleep pauses new writes and increments sleepEpoch so NO pre-sleep lease can be reused blindly after wake.
func (c *DesktopController) OnSystemSleep(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sleepEpoch++
	c.pendingReconcile = true
	c.trayState = TraySleeping
	ts := at.UnixMilli()
	c.lastSleepAt = &ts
}

// OnSystemWake records wakeup and enforces reconciliation before any further writes are permitted.
func (c *DesktopController) OnSystemWake(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pendingReconcile = true
	ts := at.UnixMilli()
	c.lastWakeAt = &ts
	if c.trayState == TraySleeping {
		c.trayState = TrayIdle
	}
}

// OnNetworkSwitch increments networkGen and enforces reconciliation (e.g. Wi-Fi -> Cellular or VPN reconnect).
func (c *DesktopController) OnNetworkSwitch(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.networkGen++
	c.pendingReconcile = true
	c.trayState = TrayNetworkChanged
	ts := at.UnixMilli()
	c.lastWakeAt = &ts
}

// CanContinueWrite enforces the P6 invariant:
// "休眠恢复先对账，拒绝把旧租约当作继续写入的许可" (docs/05-engines.md).
func (c *DesktopController) CanContinueWrite(attemptID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pendingReconcile {
		return ErrLeaseInvalidatedBySleep
	}
	if j, ok := c.journal[attemptID]; ok {
		if j.SleepEpoch != c.sleepEpoch {
			return fmt.Errorf("%w: attempt sleepEpoch=%d current=%d", ErrLeaseInvalidatedBySleep, j.SleepEpoch, c.sleepEpoch)
		}
	}
	if len(c.revokedPaths) > 0 {
		return fmt.Errorf("%w: %v", ErrDirectoryGrantRevoked, c.revokedPaths)
	}
	return nil
}

// ReconcileAfterWake compares local journal entries against server facts and decides per attempt:
// 1. If server already recorded the replica -> Action=skip_duplicate, ReleaseLock=true (NEVER write duplicate replica!)
// 2. If operation is still unconfirmed (in_flight or server unknown/no replica) -> Action=hold_lock_pending_verify, ReleaseLock=false!
// 3. Otherwise -> Action=safe_resume.
func (c *DesktopController) ReconcileAfterWake(serverFacts map[string]ServerAttemptFact, at time.Time) []ReconcileDecision {
	c.mu.Lock()
	defer c.mu.Unlock()

	decisions := make([]ReconcileDecision, 0, len(c.journal))
	for _, j := range c.journal {
		fact, hasFact := serverFacts[j.AttemptID]
		switch {
		case hasFact && fact.ReplicaExists:
			// Already completed on destination -> suppress duplicate write and safely release lock
			j.State = "confirmed"
			j.LockHeld = false
			decisions = append(decisions, ReconcileDecision{
				AttemptID:           j.AttemptID,
				BatchID:             j.BatchID,
				Action:              ReconcileSkipDuplicate,
				ReleaseLock:         true,
				DuplicateSuppressed: true,
				Reason:              fmt.Sprintf("副本 %s 已在服务端确认存在，跳过重复写入", fact.ReplicaID),
			})

		case j.State == "in_flight" || j.State == "completed_unacked" || !hasFact || fact.ServerState == "unknown":
			// Unconfirmed operation MUST NOT release repository lock!
			j.LockHeld = true
			decisions = append(decisions, ReconcileDecision{
				AttemptID:           j.AttemptID,
				BatchID:             j.BatchID,
				Action:              ReconcileHoldLockPendingVerify,
				ReleaseLock:         false,
				DuplicateSuppressed: false,
				Reason:              "未确认操作保持仓库冲突锁，等待核验目标状态与退出证明",
			})

		default:
			j.SleepEpoch = c.sleepEpoch
			decisions = append(decisions, ReconcileDecision{
				AttemptID:           j.AttemptID,
				BatchID:             j.BatchID,
				Action:              ReconcileSafeResume,
				ReleaseLock:         false,
				DuplicateSuppressed: false,
				Reason:              "对账完成，可申请新租约继续执行",
			})
		}
	}

	c.pendingReconcile = false
	ts := at.UnixMilli()
	c.lastReconciledAt = &ts
	if len(c.revokedPaths) > 0 {
		c.trayState = TrayPermissionRevoked
	} else {
		c.trayState = TrayIdle
	}
	return decisions
}

// DiagnosePermissions probes local directory grants (e.g. macOS TCC revocation or Windows ACL).
func (c *DesktopController) DiagnosePermissions(paths []string) []platform.PathPermission {
	perms := c.adapter.CheckPathPermissions(paths)
	c.mu.Lock()
	defer c.mu.Unlock()
	var revoked []string
	for _, p := range perms {
		if p.Revoked || !p.Readable {
			revoked = append(revoked, p.Path)
		}
	}
	c.revokedPaths = revoked
	if len(revoked) > 0 {
		c.trayState = TrayPermissionRevoked
	} else if c.trayState == TrayPermissionRevoked {
		c.trayState = TrayIdle
	}
	return perms
}

// Snapshot returns current tray & lifecycle state.
func (c *DesktopController) Snapshot() TraySnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	active := 0
	for _, j := range c.journal {
		if j.State == "in_flight" {
			active++
		}
	}
	revoked := append([]string(nil), c.revokedPaths...)
	if revoked == nil {
		revoked = []string{}
	}
	return TraySnapshot{
		Platform:         c.adapter.OS(),
		ServiceMode:      c.serviceMode,
		TrayState:        c.trayState,
		SleepEpoch:       c.sleepEpoch,
		NetworkGen:       c.networkGen,
		PendingReconcile: c.pendingReconcile,
		ActiveAttempts:   active,
		RevokedPaths:     revoked,
		LastSleepAt:      c.lastSleepAt,
		LastWakeAt:       c.lastWakeAt,
		LastReconciledAt: c.lastReconciledAt,
	}
}
