package api

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/ingest"
)

type domainOperator interface {
	RunDomainOp(context.Context, ingest.DomainOpRequest) (graph.DomainOp, error)
	UndoDomainOp(context.Context, string) (graph.DomainOp, error)
}

func (s *Server) handleDomainAdmin(w http.ResponseWriter, r *http.Request) {
	// Trust the socket peer, never proxy headers. Edge traffic has a non-loopback
	// peer and these paths are also absent from its public allowlist.
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	if err != nil || ip == nil || !ip.IsLoopback() {
		writeError(w, http.StatusForbidden, "loopback_only", "domain admin routes require a loopback peer")
		return
	}
	var req struct {
		DocumentIDs []string `json:"document_ids"`
		Domain      string   `json:"domain"`
		OpID        string   `json:"op_id"`
		From        string   `json:"from"`
		Into        string   `json:"into"`
		Name        string   `json:"name"`
		Parent      *string  `json:"parent"`
	}
	if !readJSON(w, r, jsonBodyCap, &req) {
		return
	}
	action := r.PathValue("action")
	var op graph.DomainOp
	status := http.StatusAccepted
	createdDomain := ""
	switch action {
	case "rename", "create", "parent":
		if !graph.ValidDomain(req.Domain) || (action == "rename" && req.Name == "") || (action == "parent" && req.Parent == nil) {
			err = graph.ErrInvalidDomainOp
		} else if s.store == nil {
			err = ingest.ErrStore
		} else {
			switch action {
			case "rename":
				op, err = s.store.RenameDomain(r.Context(), req.Domain, req.Name)
			case "create":
				status, createdDomain = http.StatusCreated, req.Domain
				parent := ""
				if req.Parent != nil {
					parent = *req.Parent
				}
				op, err = s.store.CreateDomain(r.Context(), req.Domain, req.Name, parent)
			case "parent":
				status = http.StatusOK
				op, err = s.store.SetDomainParent(r.Context(), req.Domain, *req.Parent)
			}
		}
	default:
		p, ok := s.in.(domainOperator)
		if !ok {
			writeError(w, 501, "domain_ops_disabled", "no domain admin pipeline wired")
			return
		}
		switch action {
		case "move":
			op, err = p.RunDomainOp(r.Context(), ingest.DomainOpRequest{OpID: req.OpID, Action: action, DocIDs: req.DocumentIDs, Target: req.Domain})
		case "merge":
			op, err = p.RunDomainOp(r.Context(), ingest.DomainOpRequest{OpID: req.OpID, Action: action, From: req.From, Target: req.Into})
		case "undo":
			if req.OpID == "" {
				err = graph.ErrInvalidDomainOp
			} else {
				op, err = p.UndoDomainOp(r.Context(), req.OpID)
			}
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, graph.ErrSchemaNotV4):
			writeDomainOpConflict(w, "schema_not_v4", err, op)
		case errors.Is(err, graph.ErrNotDone):
			writeDomainOpConflict(w, "not_done", err, op)
		case errors.Is(err, graph.ErrDomainHasProducts):
			writeDomainOpConflict(w, "domain_has_products", err, op)
		case errors.Is(err, graph.ErrDomainExists):
			writeError(w, http.StatusConflict, "domain_exists", err.Error())
		case errors.Is(err, graph.ErrDomainBusy):
			writeError(w, http.StatusConflict, "domain_busy", err.Error())
		case errors.Is(err, graph.ErrDomainLinked):
			writeDomainOpConflict(w, "domain_linked", err, op)
		case errors.Is(err, graph.ErrNotFound):
			writeError(w, 404, "not_found", err.Error())
		case errors.Is(err, graph.ErrInvalidDomainOp):
			writeError(w, 400, "invalid_domain_op", err.Error())
		default:
			writeStoreError(w, err, "domain operation")
		}
		return
	}
	writeJSON(w, status, struct {
		OpID      string   `json:"op_id"`
		State     string   `json:"state"`
		Remaining []string `json:"remaining,omitempty"`
		Skipped   []string `json:"skipped,omitempty"`
		Domain    string   `json:"domain,omitempty"`
	}{op.OpID, op.State, op.Remaining, op.Skipped, createdDomain})
}

func writeDomainOpConflict(w http.ResponseWriter, kind string, err error, op graph.DomainOp) {
	if op.State == "failed" && len(op.Remaining) > 0 && len(op.Remaining) < len(op.Docs) {
		writeJSON(w, http.StatusConflict, struct {
			errorBody
			OpID      string   `json:"op_id"`
			State     string   `json:"state"`
			Remaining []string `json:"remaining"`
		}{errorBody{Error: kind, Detail: err.Error()}, op.OpID, op.State, op.Remaining})
		return
	}
	writeError(w, http.StatusConflict, kind, err.Error())
}
