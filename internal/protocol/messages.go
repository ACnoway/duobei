package protocol

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
)

const ProtocolVersion = 1

// CaptureOp selects the single device-local profile. Offer and start carry only
// the pinned repository ID, never paths, command arguments or credentials.
const CaptureOp = "profile.capture"

type CaptureProfile struct {
	Source   string `json:"source"`
	Repo     string `json:"repo"`
	NativeID string `json:"nativeId"`
}

const (
	TypeHello            = "hello"
	TypeChallenge        = "challenge"
	TypeProof            = "proof"
	TypeReady            = "ready"
	TypeHeartbeat        = "heartbeat"
	TypeTaskOffer        = "task.offer"
	TypeTaskAccept       = "task.accept"
	TypeTaskReject       = "task.reject"
	TypeTaskStart        = "task.start"
	TypeTaskProgress     = "task.progress"
	TypeTaskResult       = "task.result"
	TypeAck              = "ack"
	TypeLeaseRenew       = "lease.renew"
	TypeLeaseGranted     = "lease.granted"
	TypeTaskCancel       = "task.cancel"
	TypeTaskStopped      = "task.stopped"
	TypeReconcileReport  = "reconcile.report"
	TypeReconcileResolve = "reconcile.resolve"
	TypeError            = "error"
)

type Envelope struct {
	V          int             `json:"v"`
	Type       string          `json:"type"`
	MessageID  string          `json:"messageId"`
	NodeID     string          `json:"nodeId,omitempty"`
	Generation int             `json:"generation,omitempty"`
	AttemptID  string          `json:"attemptId,omitempty"`
	Epoch      int             `json:"epoch,omitempty"`
	Seq        int             `json:"seq,omitempty"`
	Payload    json.RawMessage `json:"payload,omitempty"`
}

type HelloPayload struct {
	NodeID       string          `json:"nodeId"`
	PublicKeyB64 string          `json:"publicKey"`
	Version      string          `json:"version"`
	Capabilities json.RawMessage `json:"capabilities"`
}

type ChallengePayload struct {
	ServerID     string `json:"serverId"`
	NodeID       string `json:"nodeId"`
	ConnectionID string `json:"connectionId"`
	Nonce        string `json:"nonce"`
	ExpiresAt    int64  `json:"expiresAt"`
}

type ProofPayload struct {
	ConnectionID string `json:"connectionId"`
	Nonce        string `json:"nonce"`
	SignatureB64 string `json:"signature"`
}

type ReadyPayload struct {
	NodeID       string `json:"nodeId"`
	Generation   int    `json:"generation"`
	ConnectionID string `json:"connectionId"`
	HeartbeatSec int    `json:"heartbeatSeconds"`
}

type TaskOfferPayload struct {
	StepRunID    string `json:"stepRunId"`
	Op           string `json:"op"` // capture, restore, probe, hook
	FlowRev      int    `json:"flowRev,omitempty"`
	TargetID     string `json:"targetId,omitempty"`
	GrantRev     int    `json:"grantRev,omitempty"`
	LeaseSeconds int    `json:"leaseSeconds"`
}

type TaskStartPayload struct {
	Op      string            `json:"op"`
	Spec    json.RawMessage   `json:"spec"`
	Secrets map[string]string `json:"secrets,omitempty"`
}

type TaskResultPayload struct {
	Outcome     string          `json:"outcome"` // succeeded, incomplete, failed, cancelled
	ExitCode    int             `json:"exitCode"`
	Complete    bool            `json:"complete"`
	SnapshotID  string          `json:"snapshotId,omitempty"`
	RetryClass  string          `json:"retryClass,omitempty"`
	SafeMessage string          `json:"safeMessage,omitempty"`
	Data        json.RawMessage `json:"data,omitempty"`
}

type AckPayload struct {
	AckSeq    int    `json:"ackSeq"`
	Duplicate bool   `json:"duplicate,omitempty"`
	MessageID string `json:"messageId,omitempty"`
}

type LeaseGrantedPayload struct {
	LeaseUntil int64 `json:"leaseUntil"`
}

type ReconcileItem struct {
	AttemptID string             `json:"attemptId"`
	Epoch     int                `json:"epoch"`
	LastSeq   int                `json:"lastSeq"`
	State     string             `json:"state"` // running, finished
	Result    *TaskResultPayload `json:"result,omitempty"`
}

type ReconcileReportPayload struct {
	Items []ReconcileItem `json:"items"`
}

type ReconcileResolution struct {
	AttemptID string `json:"attemptId"`
	Action    string `json:"action"` // acked, continue, cancel, unknown_hold
	AckSeq    int    `json:"ackSeq,omitempty"`
}

type ReconcileResolvePayload struct {
	Resolutions []ReconcileResolution `json:"resolutions"`
}

// CanonicalChallengeBytes builds the domain-separated signing message for WSS device authentication.
func CanonicalChallengeBytes(serverID, nodeID, connID, nonce string, expiresAt int64) []byte {
	return []byte(fmt.Sprintf("duobei:v1:challenge:%s:%s:%s:%s:%d", serverID, nodeID, connID, nonce, expiresAt))
}

func SignChallenge(priv ed25519.PrivateKey, serverID, nodeID, connID, nonce string, expiresAt int64) string {
	sig := ed25519.Sign(priv, CanonicalChallengeBytes(serverID, nodeID, connID, nonce, expiresAt))
	return base64.StdEncoding.EncodeToString(sig)
}

func VerifyChallenge(pub ed25519.PublicKey, serverID, nodeID, connID, nonce string, expiresAt int64, sigB64 string) bool {
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || len(sig) != ed25519.SignatureSize || len(pub) != ed25519.PublicKeySize {
		return false
	}
	return ed25519.Verify(pub, CanonicalChallengeBytes(serverID, nodeID, connID, nonce, expiresAt), sig)
}

func SignEnrollProof(priv ed25519.PrivateKey, token string) string {
	sig := ed25519.Sign(priv, []byte("duobei:v1:enroll:"+token))
	return base64.StdEncoding.EncodeToString(sig)
}

func VerifyEnrollProof(pub ed25519.PublicKey, token, sigB64 string) bool {
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || len(sig) != ed25519.SignatureSize || len(pub) != ed25519.PublicKeySize {
		return false
	}
	return ed25519.Verify(pub, []byte("duobei:v1:enroll:"+token), sig)
}
