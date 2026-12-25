package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
)

type User struct {
	ID           string `json:"id"`
	Login        string `json:"login"`
	PasswordHash string `json:"-"`
	Disabled     bool   `json:"disabled"`
	CreatedAt    int64  `json:"createdAt"`
}

type Node struct {
	ID               string          `json:"id"`
	OwnerID          string          `json:"ownerId"`
	Name             string          `json:"name"`
	PublicKey        []byte          `json:"-"`
	Generation       int             `json:"generation"`
	CapabilitiesJSON json.RawMessage `json:"capabilities"`
	Address          string          `json:"address,omitempty"`
	SeenAt           *int64          `json:"seenAt,omitempty"`
	RevokedAt        *int64          `json:"revokedAt,omitempty"`
	IsLocal          bool            `json:"isLocal"`
}

type Credential struct {
	ID          string `json:"id"`
	OwnerID     string `json:"ownerId"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Version     int    `json:"version"`
	KeyVersion  int    `json:"keyVersion"`
	WrappedKey  []byte `json:"-"`
	SealedValue []byte `json:"-"`
	RevokedAt   *int64 `json:"revokedAt,omitempty"`
	UpdatedAt   int64  `json:"updatedAt"`
}

type Endpoint struct {
	ID         string          `json:"id"`
	OwnerID    string          `json:"ownerId"`
	Name       string          `json:"name"`
	Kind       string          `json:"kind"`
	NodeID     *string         `json:"nodeId,omitempty"`
	ConfigJSON json.RawMessage `json:"config"`
	ProbeJSON  json.RawMessage `json:"probe,omitempty"`
}

type Repository struct {
	ID             string  `json:"id"`
	EndpointID     string  `json:"endpointId"`
	Name           string  `json:"name"`
	Locator        string  `json:"locator"`
	PhysicalKey    string  `json:"physicalKey"`
	NativeID       *string `json:"nativeId,omitempty"`
	Origin         string  `json:"origin"`
	ReadRef        *string `json:"readRef,omitempty"`
	WriteRef       *string `json:"writeRef,omitempty"`
	MaintenanceRef *string `json:"maintenanceRef,omitempty"`
	SecretRef      *string `json:"secretRef,omitempty"`
	CanWrite       bool    `json:"canWrite"`
	CanMaintain    bool    `json:"canMaintain"`
	GrantRev       int     `json:"grantRev"`
	DetachedAt     *int64  `json:"detachedAt,omitempty"`
	CreatedAt      int64   `json:"createdAt"`
}

type Flow struct {
	ID        string          `json:"id"`
	OwnerID   string          `json:"ownerId"`
	Name      string          `json:"name"`
	Enabled   bool            `json:"enabled"`
	ActiveRev int             `json:"activeRev"`
	Defaults  json.RawMessage `json:"defaults,omitempty"`
}

type FlowStep struct {
	FlowID        string          `json:"flowId"`
	Rev           int             `json:"rev"`
	StepID        string          `json:"id"`
	Op            string          `json:"op"`
	RunnerID      string          `json:"runnerId"`
	SourceID      *string         `json:"sourceId,omitempty"`
	TargetID      *string         `json:"targetId,omitempty"`
	ConfigJSON    json.RawMessage `json:"config"`
	Requires      []string        `json:"requires"`
	Schedule      json.RawMessage `json:"schedule"`
	NextAt        *int64          `json:"nextAt,omitempty"`
	DispatchError string          `json:"dispatchError,omitempty"`
	WaitingCopies int             `json:"waitingCopies,omitempty"`
	PendingCopies int             `json:"pendingCopies,omitempty"`
	FailedCopies  int             `json:"failedCopies,omitempty"`
}

type FlowRun struct {
	ID         string `json:"id"`
	FlowID     string `json:"flowId"`
	Rev        int    `json:"flowRev"`
	TriggerKey string `json:"triggerKey"`
	State      string `json:"state"`
	StartedAt  int64  `json:"startedAt"`
	FinishedAt *int64 `json:"finishedAt,omitempty"`
}

type StepRun struct {
	ID          string  `json:"id"`
	RunID       string  `json:"runId"`
	FlowID      string  `json:"flowId"`
	Rev         int     `json:"flowRev"`
	StepID      string  `json:"stepId"`
	State       string  `json:"state"`
	AvailableAt *int64  `json:"availableAt,omitempty"`
	InputDigest *string `json:"inputDigest,omitempty"`
}

type Attempt struct {
	ID         string          `json:"id"`
	StepRunID  string          `json:"stepRunId"`
	AttemptNo  int             `json:"attemptNo"`
	NodeID     string          `json:"nodeId"`
	Epoch      int             `json:"epoch"`
	LeaseUntil int64           `json:"leaseUntil"`
	LastSeq    int             `json:"lastSeq"`
	State      string          `json:"state"`
	ResultJSON json.RawMessage `json:"result,omitempty"`
}

type Batch struct {
	ID         string  `json:"id"`
	FlowID     *string `json:"flowId,omitempty"`
	CaptureRun *string `json:"captureRun,omitempty"`
	CapturedAt int64   `json:"capturedAt"`
	Complete   bool    `json:"complete"`
	Provenance string  `json:"provenance"`
}

type Replica struct {
	ID            string          `json:"id"`
	BatchID       string          `json:"batchId"`
	RepoID        string          `json:"repoId"`
	Format        string          `json:"format"`
	Locator       string          `json:"locator"`
	ParentReplica *string         `json:"parentReplica,omitempty"`
	Digest        *string         `json:"digest,omitempty"`
	State         string          `json:"state"`
	MetaJSON      json.RawMessage `json:"meta,omitempty"`
	CapturedAt    int64           `json:"capturedAt,omitempty"`
	Complete      bool            `json:"complete,omitempty"`
	Provenance    string          `json:"provenance,omitempty"`
}

type AuditEntry struct {
	Seq       int64  `json:"seq"`
	Actor     string `json:"actor"`
	Action    string `json:"action"`
	Resource  string `json:"resource"`
	Decision  string `json:"decision"`
	RequestID string `json:"requestId"`
	At        int64  `json:"at"`
}

type Job struct {
	ID          string          `json:"id"`
	Kind        string          `json:"kind"`
	State       string          `json:"state"`
	RefID       *string         `json:"refId,omitempty"`
	PayloadJSON json.RawMessage `json:"payload,omitempty"`
	ResultJSON  json.RawMessage `json:"result,omitempty"`
	ErrorJSON   json.RawMessage `json:"error,omitempty"`
	CreatedAt   int64           `json:"createdAt"`
	UpdatedAt   int64           `json:"updatedAt"`
}

type AttemptLog struct {
	ID        int64  `json:"id"`
	AttemptID string `json:"attemptId"`
	Seq       int    `json:"seq"`
	Level     string `json:"level"`
	Message   string `json:"message"`
	CreatedAt int64  `json:"createdAt"`
}

// RecordAudit inserts an immutable audit record.
func (d *DB) RecordAudit(ctx context.Context, actor, action, resource, decision, requestID string) error {
	_, err := d.SQL.ExecContext(ctx,
		`INSERT INTO audit(actor, action, resource, decision, request_id, at) VALUES(?,?,?,?,?,?)`,
		actor, action, resource, decision, requestID, NowMillis(),
	)
	return err
}

// AcquireRepoHolds acquires R or W holds in a single transaction, enforcing reader/writer exclusion.
func AcquireRepoHoldsTx(ctx context.Context, tx *sql.Tx, attemptID string, reqs map[string]string) error {
	for repoID, mode := range reqs {
		if mode != "R" && mode != "W" {
			return fmt.Errorf("invalid hold mode %q", mode)
		}
		var count int
		if mode == "W" {
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM repo_holds WHERE repo_id=?`, repoID).Scan(&count); err != nil {
				return err
			}
		} else {
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM repo_holds WHERE repo_id=? AND mode='W'`, repoID).Scan(&count); err != nil {
				return err
			}
		}
		if count > 0 {
			return fmt.Errorf("%w: repository %s is busy", ErrConflict, repoID)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO repo_holds(repo_id, attempt_id, mode) VALUES(?,?,?)`, repoID, attemptID, mode); err != nil {
			if IsRepoHoldConflict(err) {
				return ErrConflict
			}
			return err
		}
	}
	return nil
}

// ReleaseRepoHoldsTx releases all holds belonging to attemptID.
func ReleaseRepoHoldsTx(ctx context.Context, tx *sql.Tx, attemptID string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM repo_holds WHERE attempt_id=?`, attemptID)
	return err
}
