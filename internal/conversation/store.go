package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrNotFound            = errors.New("response not found")
	ErrConversationDeleted = errors.New("conversation deleted")
	ErrCapacity            = errors.New("conversation storage capacity reached")
	ErrConflict            = errors.New("conversation write conflicts with existing state")
	ErrReplayLimit         = errors.New("conversation replay exceeds the read budget")
)

// Principal distinguishes callers even when their names are identical.
type Principal struct {
	Source string
	Name   string
}

// Access binds a read or deletion to a principal. An empty domain selects
// the stored domain for an ID lookup.
type Access struct {
	Principal Principal
	Domain    string
}

type Conversation struct {
	ID                               string
	Access                           Access
	User                             string
	CreatedAt, LastUsedAt, DeletedAt time.Time
}

type HistoryTurn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type ProductRef struct {
	ID      string
	Aliases []string
}

type PassageRef struct {
	ID, DocumentID string
}

type Evidence struct {
	Products      []ProductRef
	Passages      []PassageRef
	CitedProducts []string
	CitedPassages []string
}

type Turn struct {
	Input, Output     string
	History           []HistoryTurn
	ContextProductIDs []string
	Evidence          Evidence
	Cards             []string
}

type Checkpoint struct {
	Summary  string
	Evidence Evidence
	Cards    []string
}

type ResponseRecord struct {
	ID, ConversationID, PreviousID                            string
	Access                                                    Access
	User                                                      string
	StartedAt                                                 time.Time
	CreatedAt                                                 time.Time
	Model, InstructionsMode, InstructionsSHA256, Instructions string
	AuthorizationScope                                        []string
	Turn                                                      Turn
	// Rendered is the full response, including this turn's tool calls and usage.
	Rendered   json.RawMessage
	Checkpoint *Checkpoint
	Bytes      int
}

// A delayed timer must not allow a first turn to commit after its create
// window. A missing request timestamp has no age to check.
func checkCreateAge(rec ResponseRecord, now time.Time, window time.Duration) error {
	if rec.PreviousID == "" && !rec.StartedAt.IsZero() && now.Sub(rec.StartedAt) >= window {
		return context.DeadlineExceeded
	}
	return nil
}

type Head struct {
	ConversationID string
	Domain, User   string
	Revision       uint64
}

type Replay struct {
	Head               Head
	AuthorizationScope []string
	Checkpoint         *Checkpoint
	Turns              []Turn
}

// ReplayCursor resumes a bounded ancestry read for the same response. Its
// zero value starts at the oldest visible entry or marks the end.
type ReplayCursor struct {
	before, oldest int
}

type ReplayPage struct {
	Replay
	Next ReplayCursor
}

// ConversationStore commits records and deletion fences atomically. Implementations
// own their copies of records and replay data. They enforce idle expiry on every
// access, including Head. A successful continuation or Touch renews the lease.
type ConversationStore interface {
	Create(context.Context, Conversation, ResponseRecord) error
	Append(context.Context, ResponseRecord) error
	// CheckWrite checks liveness and fences for an unstored response and renews
	// the parent's idle lease under the same lock. Only access, IDs, user and
	// start time are used.
	CheckWrite(context.Context, ResponseRecord) error
	Head(context.Context, Access, string) (Head, error)
	Get(context.Context, Access, string) (ResponseRecord, error)
	Replay(context.Context, Access, string) (Replay, error)
	// ReplayPage reads the oldest remaining visible turns and includes the
	// scope of the whole lineage, including checkpoint-hidden records.
	// ErrReplayLimit can carry scope when the next turn alone exceeds the cap.
	ReplayPage(context.Context, Access, string, ReplayCursor) (ReplayPage, error)
	Touch(context.Context, Access, string) error
	// SaveCheckpoint attaches a summary of the ancestors to the indicated
	// response. The rendered response is immutable.
	SaveCheckpoint(context.Context, string, string, Checkpoint) error
	Delete(context.Context, Access, string) error
	DeleteUser(context.Context, Principal, string) error
	Expire(context.Context, time.Time) (int, error)
}
