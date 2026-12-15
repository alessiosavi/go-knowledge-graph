// Package vocabulary loads curated trade terms and verifies their evidence.
package vocabulary

import (
	"context"
	"errors"
	"time"
)

type Vocabulary struct {
	Domain  string `json:"domain"`
	Version int    `json:"version"`
	Locale  string `json:"locale"`
	Terms   []Term `json:"terms"`
}

type Term struct {
	ID       string    `json:"id"`
	Phrases  []string  `json:"phrases"`
	Readings []Reading `json:"readings"`
}

type Reading struct {
	ID               string        `json:"id"`
	Label            string        `json:"label"`
	PickPhrases      []string      `json:"pick_phrases,omitempty"`
	OtherTypePhrases []string      `json:"other_type_phrases,omitempty"`
	OtherTypeNote    string        `json:"other_type_note,omitempty"`
	Passages         []PassageRef  `json:"passages"`
	Records          []RecordCheck `json:"records,omitempty"`
	ProductQuery     string        `json:"product_query"`
	ProductTypeAny   []string      `json:"product_type_any"`
	RequireAny       []string      `json:"require_any"`
}

type PassageRef struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
}

type RecordCheck struct {
	ProductID string `json:"product_id"`
	TextKey   string `json:"text_key"`
	TextValue string `json:"text_value"`
}

type Scope struct {
	Domain string
	Store  string
}

type Passage struct {
	ID                 string
	DocumentID         string
	Seq                int
	Text               []byte
	SHA256             string
	DocumentTitle      string
	Source             string
	SourceKind         string
	DocumentDate       *time.Time
	DocumentDateSource *string
}

// ErrPassageNotFound covers absent passages and passages outside the scope.
var ErrPassageNotFound = errors.New("vocabulary passage not found")

// ErrScopeUnavailable marks a missing or changed single-store binding.
var ErrScopeUnavailable = errors.New("vocabulary single-store scope unavailable")

// EvidenceChecker reads exact stored evidence within a single-store domain.
// Passage returns the raw bytes, their SHA-256, and the owning document's
// metadata from the same read. RecordText returns the stored text for the
// exact key on the canonical owner, with found=false if the scoped owner or
// key is absent.
type EvidenceChecker interface {
	Passage(ctx context.Context, scope Scope, id string) (Passage, error)
	RecordText(ctx context.Context, scope Scope, productID, textKey string) (string, bool, error)
}

// StoreBinding reads the stores bound directly to a domain.
type StoreBinding interface {
	DomainStores(ctx context.Context, domain string) (exists bool, stores []string, err error)
}

// Active is the startup snapshot of supported terms in vocabulary order.
type Active struct {
	Vocabulary
	Scope  Scope
	Digest string
}

type Status struct {
	Domain   string         `json:"domain"`
	State    string         `json:"state"`
	Reason   string         `json:"reason,omitempty"`
	Digest   string         `json:"digest"`
	Disabled []DisabledTerm `json:"disabled"`
}

type DisabledTerm struct {
	Term   string `json:"term"`
	Reason string `json:"reason"`
}
