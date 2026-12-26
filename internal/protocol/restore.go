package protocol

// Restore messages are scoped to a single authenticated connection. MessageID
// correlates one exchange; a random transfer ID spans begin/data/finish.
const (
	TypeRestoreCommand = "restore.command"
	TypeRestoreReply   = "restore.reply"
	RestoreChunkSize   = 1 << 20
)

type RestoreCommand struct {
	Action     string `json:"action"` // browse, check, begin, data, finish, abort
	Root       string `json:"root,omitempty"`
	Directory  string `json:"directory,omitempty"`
	Query      string `json:"query,omitempty"`
	TargetDir  string `json:"targetDir,omitempty"`
	TransferID string `json:"transferId,omitempty"`
	Offset     int64  `json:"offset,omitempty"` // data: start byte; finish: expected total size
	Chunk      []byte `json:"chunk,omitempty"`
	Digest     string `json:"digest,omitempty"` // finish: SHA-256 of the tar stream, lowercase hex
}

type RestoreReply struct {
	Code      string   `json:"code"` // ok, denied, not_empty, busy, failed
	Items     []string `json:"items"`
	Truncated bool     `json:"truncated"`
	Empty     bool     `json:"empty"`
}
