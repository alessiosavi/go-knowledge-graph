package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/prometheus/client_golang/prometheus"
)

func sqliteAgentStateOptions(cfg config.AgentConfig) conversation.SQLiteOptions {
	return conversation.SQLiteOptions{
		Retention: cfg.StateRetention, CreateWindow: agent.ResponseCreateWindow(cfg),
		MaxBytes: int64(cfg.StateMaxMB) << 20, MinFreeBytes: int64(cfg.StateMinFreeMB) << 20,
		ReplayMaxBytes: int64(cfg.StateHotMB) << 20,
	}
}

func startAgentState(ctx context.Context, cfg config.AgentConfig, metrics *obs.Metrics) (conversation.ConversationStore, func(), error) {
	var store conversation.ConversationStore
	var durable *conversation.SQLite
	var lock *os.File
	switch cfg.State {
	case config.AgentStateMemory:
		store = conversation.NewMemory(conversation.MemoryOptions{
			Retention: cfg.StateRetention, CreateWindow: agent.ResponseCreateWindow(cfg),
		})
	case config.AgentStateSQLite:
		path, err := conversation.ResolveSQLitePath(cfg.StatePath, true)
		if err != nil {
			return nil, nil, err
		}
		lock, err = lockAgentState(path)
		if err != nil {
			return nil, nil, err
		}
		durable, err = path.Open(ctx, sqliteAgentStateOptions(cfg))
		if err != nil {
			_ = lock.Close()
			return nil, nil, err
		}
		store = durable
		metrics.Registry().MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "gkg_agent_state_physical_bytes",
			Help: "Physical size of the SQLite conversation database and its WAL in bytes.",
		}, func() float64 {
			size, err := durable.PhysicalBytes()
			if err != nil {
				return math.NaN()
			}
			return float64(size)
		}))
	default:
		return nil, func() {}, nil
	}

	state := conversation.NewCache(store, 1024, cfg.StateHotMB<<20)
	stateContext, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Go(func() { expireAgentState(stateContext, state, cfg.StateRetention) })
	if durable != nil {
		workers.Go(func() { durable.RunMaintenance(stateContext) })
	}
	return state, func() {
		cancel()
		workers.Wait()
		if durable != nil {
			if err := durable.Close(); err != nil {
				slog.WarnContext(ctx, "agent: close SQLite conversation store", "err", err)
			}
			_ = lock.Close()
		}
	}, nil
}

func expireAgentState(ctx context.Context, store conversation.ConversationStore, retention time.Duration) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if _, err := store.Expire(ctx, now.Add(-retention)); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "agent: conversation expiry failed", "err", err)
			}
		}
	}
}

func runAgentState(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "purge" && args[0] != "backup") {
		fmt.Fprintln(stderr, "usage: gkg agent-state purge --user KEY | --conversation ID")
		fmt.Fprintln(stderr, "       gkg agent-state backup --out FILE")
		if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
			return 0
		}
		return 2
	}
	action := args[0]
	flags := flag.NewFlagSet("agent-state "+action, flag.ContinueOnError)
	flags.SetOutput(stderr)
	var user, id, out string
	switch action {
	case "purge":
		flags.StringVar(&user, "user", "", "user key to purge across all callers and domains")
		flags.StringVar(&id, "conversation", "", "conversation ID to purge")
	case "backup":
		flags.StringVar(&out, "out", "", "new file for the SQLite backup")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || flags.NFlag() != 1 || (user == "" && id == "" && out == "") {
		fmt.Fprintf(stderr, "gkg agent-state %s requires exactly one selector and a nonempty value\n", action)
		flags.PrintDefaults()
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := operateAgentState(ctx, stdout, user, id, out); err != nil {
		fmt.Fprintf(stderr, "gkg agent-state %s: %v\n", action, err)
		return 1
	}
	return 0
}

func operateAgentState(ctx context.Context, stdout io.Writer, user, id, out string) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if out != "" {
		if err := conversation.BackupSQLite(ctx, cfg.Agent.StatePath, out); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "Agent state backup created.")
		return nil
	}
	path, err := conversation.ResolveSQLitePath(cfg.Agent.StatePath, false)
	if err != nil {
		return err
	}
	lock, err := lockAgentState(path)
	if err != nil {
		return err
	}
	defer lock.Close()
	opts := sqliteAgentStateOptions(cfg.Agent)
	opts.ExistingOnly = true
	store, err := path.Open(ctx, opts)
	if err != nil {
		return err
	}
	defer store.Close()

	var count int64
	if user != "" {
		count, err = store.PurgeUser(ctx, user)
	} else {
		count, err = store.PurgeConversation(ctx, id)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Purged %d conversations.\n", count)
	return nil
}
