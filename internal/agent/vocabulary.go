package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

// VocabularyStartup holds one prepared vocabulary snapshot shared by the server
// and its status handler. Its zero value is dormant.
type VocabularyStartup struct {
	active map[string]vocabulary.Active
	status vocabularyStatus
}

type vocabularyStatus struct {
	State   string              `json:"state"`
	Domains []vocabulary.Status `json:"domains"`
}

// LoadVocabulary discovers and verifies the staged files once at startup. File
// and evidence failures stay local to the affected vocabulary.
func LoadVocabulary(ctx context.Context, cfg config.VocabularyConfig, stores vocabulary.StoreBinding, ev vocabulary.EvidenceChecker) VocabularyStartup {
	startup := VocabularyStartup{status: vocabularyStatus{State: "off", Domains: []vocabulary.Status{}}}
	if cfg.Dir == "" {
		return startup
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.StartupTimeout)
	defer cancel()
	source := vocabulary.FileSource(cfg.Dir)
	domains, err := source.Domains()
	if errors.Is(err, fs.ErrNotExist) {
		return startup
	}
	if err != nil {
		slog.Error("could not list vocabulary files", "error", err)
		startup.status.State = "error"
		return startup
	}
	for _, domain := range domains {
		active, status := loadDomainVocabulary(ctx, source, domain, stores, ev)
		startup.status.Domains = append(startup.status.Domains, status)
		switch status.State {
		case "on":
			if startup.active == nil {
				startup.active = make(map[string]vocabulary.Active)
			}
			startup.active[domain] = active
			startup.status.State = "on"
		case "error":
			if startup.status.State == "off" {
				startup.status.State = "error"
			}
		}
	}
	return startup
}

func loadDomainVocabulary(ctx context.Context, source vocabulary.Source, domain string, stores vocabulary.StoreBinding, ev vocabulary.EvidenceChecker) (vocabulary.Active, vocabulary.Status) {
	v, raw, err := source.Load(ctx, domain)
	var digest string
	if raw != nil {
		digest = fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	if err != nil {
		slog.Error("could not load vocabulary", "domain", domain, "error", err)
		return vocabulary.Active{}, vocabulary.Status{Domain: domain, State: "error", Digest: digest, Disabled: []vocabulary.DisabledTerm{}}
	}
	active, status := vocabulary.Prepare(ctx, v, digest, stores, ev)
	if status.State != "on" || len(status.Disabled) != 0 {
		slog.Error("vocabulary evidence or store binding unavailable", "domain", domain, "state", status.State, "disabled", status.Disabled)
	}
	return active, status
}

// SetVocabulary installs the prepared snapshot before the server handles requests.
func (s *Server) SetVocabulary(startup VocabularyStartup) { s.vocabulary = startup }

func (s *Server) vocabularyStatus() vocabularyStatus {
	if s.vocabulary.status.State == "" {
		return vocabularyStatus{State: "off", Domains: []vocabulary.Status{}}
	}
	return s.vocabulary.status
}
