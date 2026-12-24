// Package config loads the gkg configuration from defaults, an optional
// YAML file and environment overrides.
//
// Precedence: environment (GKG_<SECTION>_<KEY>) > YAML > defaults.
// The HTTP API key is the documented exception: GKG_API_KEY maps to
// Server.APIKey. For the furls embedder (Embedder.Provider == "furls"),
// EMBED_QUERY_FURL, EMBED_PRODUCT_FURL and EMBED_API_KEY map to the
// Embedder section — non-empty values only.
package config

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"
)

// Config is the root configuration.
type Config struct {
	Memgraph     MemgraphConfig    `yaml:"memgraph"`
	Server       ServerConfig      `yaml:"server"`
	Extractor    ExtractorConfig   `yaml:"extractor"`
	Embedder     EmbedderConfig    `yaml:"embedder"`
	ProductText  ProductTextConfig `yaml:"product_text"`
	ChunkVectors ChunkVectorConfig `yaml:"chunk_vectors"`
	Converter    ConverterConfig   `yaml:"converter"`
	Judge        JudgeConfig       `yaml:"judge"`
	GCP          GCPConfig         `yaml:"gcp"`
	Facts        FactsConfig       `yaml:"facts"`
	Domain       DomainConfig      `yaml:"domain"`
	Agent        AgentConfig       `yaml:"agent"`
	Vocabulary   VocabularyConfig  `yaml:"vocabulary"`
	Term         TermConfig        `yaml:"term"`
	Ingest       IngestConfig      `yaml:"ingest"`
	Labels       LabelsConfig      `yaml:"labels"`
	Limits       LimitsConfig      `yaml:"limits"`
}

// VocabularyConfig controls loading the private per-domain vocabulary files.
type VocabularyConfig struct {
	Dir            string        `yaml:"dir"`
	StartupTimeout time.Duration `yaml:"startup_timeout"`
}

// TermConfig bounds the trade-term read within a Responses request.
type TermConfig struct {
	Deadline     *time.Duration `yaml:"deadline"`
	ReplyReserve *time.Duration `yaml:"reply_reserve"`
}

func (c TermConfig) ReadLimits() (deadline, reserve time.Duration) {
	deadline, reserve = 3*time.Second, 10*time.Second
	if c.Deadline != nil {
		deadline = *c.Deadline
	}
	if c.ReplyReserve != nil {
		reserve = *c.ReplyReserve
	}
	return deadline, reserve
}

// MemgraphConfig points at the Memgraph instance.
type MemgraphConfig struct {
	URI      string `yaml:"uri"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
}

// ServerConfig configures the REST/MCP surface and optional profiler.
type ServerConfig struct {
	Addr             string `yaml:"addr"`
	APIKey           string `yaml:"api_key"`
	EdgeAssertionKey string `yaml:"-"`
	PprofAddr        string `yaml:"pprof_addr"` // empty disables the loopback-only listener
}

// ExtractorConfig selects the extraction provider.
type ExtractorConfig struct {
	Mode    string        `yaml:"mode"` // sidecar | openai | mock
	OpenAI  OpenAIConfig  `yaml:"openai"`
	Sidecar SidecarConfig `yaml:"sidecar"`
}

// OpenAIConfig configures an OpenAI-compatible endpoint.
type OpenAIConfig struct {
	BaseURL string `yaml:"base_url"`
	APIKey  string `yaml:"api_key"`
	Model   string `yaml:"model"`
}

// DefaultSidecarModel is the model used when no sidecar model is specified.
const DefaultSidecarModel = "glinerel-314m"

// SidecarConfig configures the local GLiNEREL sidecar.
type SidecarConfig struct {
	URL      string `yaml:"url"`
	Model    string `yaml:"model"`
	Image    string `yaml:"image"` // optional image reference for replay provenance
	TimeoutS int    `yaml:"timeout_s"`
}

// EmbedderConfig configures the optional embedding provider.
type EmbedderConfig struct {
	Enabled     bool   `yaml:"enabled"`
	Provider    string `yaml:"provider"` // "" (openai default) | openai | furls
	BaseURL     string `yaml:"base_url"`
	APIKey      string `yaml:"api_key"`
	Model       string `yaml:"model"`
	Dim         int    `yaml:"dim"`
	QueryFURL   string `yaml:"query_furl"`   // furls: the embed_query Function URL
	ProductFURL string `yaml:"product_furl"` // furls: the embed_product Function URL
	BatchSize   int    `yaml:"batch_size"`   // furls: entries per request (0 = one request)
}

const (
	defaultProductTextSearchTimeout = 1500 * time.Millisecond
	defaultProductTextAutoTimeout   = 300 * time.Millisecond
)

// ProductTextConfig controls product-value meaning search and its backfill.
type ProductTextConfig struct {
	Search         bool          `yaml:"search"`
	SearchTimeout  time.Duration `yaml:"search_timeout"`
	AutoTimeout    time.Duration `yaml:"auto_timeout"`
	Floor          *float64      `yaml:"floor"`
	Embed          string        `yaml:"embed"` // run | pause
	EmbedPause     time.Duration `yaml:"embed_pause"`
	EmbedMaxIngest int           `yaml:"embed_max_ingest"`
	MaxVectors     int           `yaml:"max_vectors"`
}

// ConverterConfig configures the optional high-quality document converter
// (a docling-serve sidecar).
type ConverterConfig struct {
	Mode             string  `yaml:"mode"` // off | docling
	URL              string  `yaml:"url"`
	APIKey           string  `yaml:"api_key"`
	TimeoutS         int     `yaml:"timeout_s"`
	SyncWaitS        int     `yaml:"sync_wait_s"`        // 0 derives from the request timeout
	DocumentTimeoutS int     `yaml:"document_timeout_s"` // 0 derives from the sync wait
	MaxResponseMB    int     `yaml:"max_response_mb"`
	Images           bool    `yaml:"images"`
	OCREngine        string  `yaml:"ocr_engine"`
	OCRLang          string  `yaml:"ocr_lang"` // comma-separated, engine codes (Tesseract: eng,ita); empty sends none
	MaxImageMP       float64 `yaml:"max_image_mp"`
}

const defaultConverterTimeoutS = 300

// EffectiveTimeoutS is the HTTP request budget in seconds.
func (c ConverterConfig) EffectiveTimeoutS() int {
	if c.TimeoutS <= 0 {
		return defaultConverterTimeoutS
	}
	return c.TimeoutS
}

// EffectiveSyncWaitS is the converter's synchronous wait in seconds.
func (c ConverterConfig) EffectiveSyncWaitS() int {
	if c.SyncWaitS != 0 {
		return c.SyncWaitS
	}
	return max(10, c.EffectiveTimeoutS()-20)
}

// EffectiveDocumentTimeoutS is the conversion budget in seconds.
func (c ConverterConfig) EffectiveDocumentTimeoutS() int {
	if c.DocumentTimeoutS != 0 {
		return c.DocumentTimeoutS
	}
	syncWait := c.EffectiveSyncWaitS()
	return max(1, syncWait-max(30, syncWait/10))
}

// JudgeConfig configures the optional online verification judge.
type JudgeConfig struct {
	Auth            string   `yaml:"auth"`
	Temperature     *float64 `yaml:"temperature"`
	MaxTokens       *int     `yaml:"max_tokens"`
	ReasoningEffort *string  `yaml:"reasoning_effort"`
	Mode            string   `yaml:"mode"` // off | low-confidence | sample | all
	StoreInputs     bool     `yaml:"store_inputs"`
	VerifyFloor     float64  `yaml:"verify_floor"`
	SamplePct       float64  `yaml:"sample_pct"`
	BaseURL         string   `yaml:"base_url"`
	APIKey          string   `yaml:"api_key"`
	Model           string   `yaml:"model"`
}

// FactsConfig controls fact confirmation and read visibility.
type FactsConfig struct {
	RequireConfirmation  bool `yaml:"require_confirmation"`
	AllowUnverifiedReads bool `yaml:"allow_unverified_reads"`
}

// DomainConfig configures automatic domain assignment and migration seeding.
type DomainConfig struct {
	Tau         float64 `yaml:"tau"`
	Delta       float64 `yaml:"delta"`
	TauOverride float64 `yaml:"tau_override"`
	SeedFile    string  `yaml:"seed_file"`
}

const (
	// DefaultAgentBaseURL is the base URL used when no agent endpoint is specified.
	DefaultAgentBaseURL = "https://api.openai.com/v1"
	// DefaultAgentModel is the model used when no agent model is specified.
	DefaultAgentModel           = "deepseek-v4.1-flash"
	defaultAgentSearchProducts  = 3
	defaultAgentMaxCallsPerStep = 16
	defaultAgentMaxToolCalls    = 64
	maxAgentCallsPerStep        = 32
	defaultAgentParallelTools   = 4
	maxAgentParallelTools       = 16

	// MaxAnswerProducts is both the default and the largest supported product cap.
	MaxAnswerProducts = 10
	AgentLogOff       = "off"
	AgentLogCalls     = "calls"
	AgentLogFull      = "full"
)

const (
	AgentStateOff    = "off"
	AgentStateMemory = "memory"
	AgentStateSQLite = "sqlite"
)

const DefaultAgentCompactTokens = 256000

// AgentConfig configures the optional "Ask the graph" LLM agent served at
// POST /v1/agent/ask. Disabled by default; the endpoint answers 501 while
// disabled and the web UI hides its ask panel.
type AgentConfig struct {
	Auth                string        `yaml:"auth"`
	Temperature         *float64      `yaml:"temperature"`
	MaxTokens           *int          `yaml:"max_tokens"`
	ReasoningEfforts    []string      `yaml:"reasoning_efforts"`
	TopKEnabled         bool          `yaml:"top_k_enabled"`
	Enabled             bool          `yaml:"enabled"`
	AnswerEnabled       bool          `yaml:"answer_enabled"`
	AskView             bool          `yaml:"ask_view"` // Owner: Claude (gkg refactor plan T8). Remove with the old text path after seven days enabled on every server.
	AnswerMaxProducts   int           `yaml:"answer_max_products"`
	Stream              bool          `yaml:"stream"` // stream the provider response (GKG_AGENT_STREAM; default true)
	BaseURL             string        `yaml:"base_url"`
	APIKey              string        `yaml:"api_key"`
	Model               string        `yaml:"model"`
	State               string        `yaml:"state"`
	StatePath           string        `yaml:"state_path"`
	StateMaxMB          int           `yaml:"state_max_mb"`
	StateMinFreeMB      int           `yaml:"state_min_free_mb"`
	StateHotMB          int           `yaml:"state_hot_mb"`
	StateRetention      time.Duration `yaml:"state_retention"`
	Log                 string        `yaml:"log"`
	MaxSteps            int           `yaml:"max_steps"` // tool-turn budget per ask (clamped 1..30)
	MaxCallsPerStep     int           `yaml:"max_calls_per_step"`
	MaxToolCalls        int           `yaml:"max_tool_calls"`
	ParallelTools       int           `yaml:"parallel_tools"`
	TimeoutS            int           `yaml:"timeout_s"`         // whole-ask budget in seconds
	ContextBudgetKB     int           `yaml:"context_budget_kb"` // cumulative tool-result transcript budget (default 256 KiB)
	CompactTokens       int           `yaml:"compact_tokens"`
	ContextWindowTokens int           `yaml:"context_window_tokens"` // zero when the model window is unknown
	SearchProducts      int           `yaml:"search_products"`       // product slots in mixed search before applying the result limit
}

// SearchProductSlots also supplies the default for callers using a literal Config.
func (c AgentConfig) SearchProductSlots() int {
	if c.SearchProducts == 0 {
		return defaultAgentSearchProducts
	}
	return c.SearchProducts
}

// AnswerProductLimit also supplies the default for callers using a literal Config.
func (c AgentConfig) AnswerProductLimit() int {
	if c.AnswerMaxProducts <= 0 {
		return MaxAnswerProducts
	}
	return min(c.AnswerMaxProducts, MaxAnswerProducts)
}

// ToolCallLimit also supplies the default for callers using a literal Config.
func (c AgentConfig) ToolCallLimit() int {
	if c.MaxCallsPerStep <= 0 {
		return defaultAgentMaxCallsPerStep
	}
	return min(c.MaxCallsPerStep, maxAgentCallsPerStep)
}

// ToolConcurrency also supplies the default for callers using a literal Config.
func (c AgentConfig) ToolConcurrency() int {
	if c.ParallelTools <= 0 {
		return defaultAgentParallelTools
	}
	return min(c.ParallelTools, maxAgentParallelTools)
}

// ResponseToolCallLimit bounds total executed tools on the Responses route.
func (c AgentConfig) ResponseToolCallLimit() int {
	if c.MaxToolCalls <= 0 {
		return defaultAgentMaxToolCalls
	}
	return c.MaxToolCalls
}

// IngestConfig tunes the ingestion pipeline.
type IngestConfig struct {
	StoplistFile     string  `yaml:"stoplist_file"`
	SpoolDir         string  `yaml:"spool_dir"`
	SpoolMaxCount    int     `yaml:"spool_max_count"`
	SpoolMaxBytes    int     `yaml:"spool_max_bytes"`
	MaxUploadMB      int     `yaml:"max_upload_mb"`
	MaxURLMB         int     `yaml:"max_url_mb"`
	MaxChunks        int     `yaml:"max_chunks"`
	StoreFloor       float64 `yaml:"store_floor"`
	AssertFloor      float64 `yaml:"assert_floor"`
	ChunkWords       int     `yaml:"chunk_words"`
	OverlapSentences int     `yaml:"overlap_sentences"`
	ChunkDedup       string  `yaml:"chunk_dedup"` // off | exact | near
	JaccardThreshold float64 `yaml:"jaccard_threshold"`
	FetchTimeoutS    int     `yaml:"fetch_timeout_s"`
	FetchProxy       string  `yaml:"fetch_proxy,omitempty" json:"-"`
	FetchRetries     int     `yaml:"fetch_retries"`
	MaxRedirects     int     `yaml:"max_redirects"`
}

// FetchProxyURL parses the optional proxy without exposing its userinfo in errors.
func (c IngestConfig) FetchProxyURL() (*url.URL, error) {
	if c.FetchProxy == "" {
		return nil, nil
	}
	proxy, err := url.Parse(c.FetchProxy)
	if err != nil {
		return nil, errors.New("config: GKG_INGEST_FETCH_PROXY must be a valid URL")
	}
	// http only: net/http sends an HTTP/1.1 CONNECT even when an https
	// proxy negotiates h2, which a strict proxy rejects.
	if proxy.Scheme != "http" {
		return nil, errors.New("config: GKG_INGEST_FETCH_PROXY must use the http scheme")
	}
	if proxy.Hostname() == "" {
		return nil, errors.New("config: GKG_INGEST_FETCH_PROXY URL must have a host")
	}
	if port := proxy.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return nil, errors.New("config: GKG_INGEST_FETCH_PROXY port must be between 1 and 65535")
		}
	}
	return proxy, nil
}

// Use a method-free copy for config dumps to omit the proxy credential.
type ingestConfigDump IngestConfig

func (c IngestConfig) dump() ingestConfigDump {
	c.FetchProxy = ""
	return ingestConfigDump(c)
}

func (c IngestConfig) String() string            { return fmt.Sprintf("%+v", c.dump()) }
func (c IngestConfig) GoString() string          { return fmt.Sprintf("%#v", c.dump()) }
func (c IngestConfig) MarshalYAML() (any, error) { return c.dump(), nil }

// LabelsConfig locates label presets.
type LabelsConfig struct {
	PresetsDir string `yaml:"presets_dir"`
}

const defaultReadTimeoutMS = 15000

// LimitsConfig caps request-path reads.
type LimitsConfig struct {
	CypherRows      int `yaml:"cypher_rows"`
	CypherTimeoutMS int `yaml:"cypher_timeout_ms"`
	ReadTimeoutMS   int `yaml:"read_timeout_ms"`
}

// ReadTimeout is the effective timeout for non-Cypher reads.
func (c LimitsConfig) ReadTimeout() time.Duration {
	ms := int64(c.ReadTimeoutMS)
	if ms <= 0 {
		ms = defaultReadTimeoutMS
	}
	return time.Duration(min(ms, math.MaxInt64/int64(time.Millisecond))) * time.Millisecond
}

func defaults() Config {
	return Config{
		Memgraph: MemgraphConfig{URI: "bolt://localhost:7687"},
		Server:   ServerConfig{Addr: ":8080"},
		Vocabulary: VocabularyConfig{
			Dir: "/etc/gkg/data/vocabulary", StartupTimeout: 10 * time.Second,
		},
		Extractor: ExtractorConfig{
			Mode:    "sidecar",
			OpenAI:  OpenAIConfig{BaseURL: "https://api.openai.com/v1", Model: "deepseek-v4.1-flash"},
			Sidecar: SidecarConfig{URL: "http://localhost:8090", Model: DefaultSidecarModel, TimeoutS: 300},
		},
		Embedder: EmbedderConfig{
			Enabled: false,
			BaseURL: "https://api.openai.com/v1",
			Dim:     768,
		},
		ChunkVectors: ChunkVectorConfig{Mode: ChunkVectorsOff},
		ProductText: ProductTextConfig{
			SearchTimeout:  defaultProductTextSearchTimeout,
			AutoTimeout:    defaultProductTextAutoTimeout,
			Embed:          "run",
			EmbedPause:     250 * time.Millisecond,
			EmbedMaxIngest: 2,
			MaxVectors:     65_536,
		},
		Converter: ConverterConfig{
			Mode:          "docling",
			URL:           "http://localhost:5001",
			TimeoutS:      defaultConverterTimeoutS,
			MaxResponseMB: 32,
			Images:        true,
			OCREngine:     "tesseract",
			OCRLang:       "eng",
			MaxImageMP:    12.5,
		},
		GCP: GCPConfig{Credentials: "metadata"},
		Judge: JudgeConfig{
			Auth:        AuthStatic,
			Mode:        "off",
			VerifyFloor: 0.35,
			SamplePct:   10,
			BaseURL:     "https://api.openai.com/v1",
		},
		Domain: DomainConfig{Tau: 0.05, Delta: 0.02, TauOverride: 0.15},
		Agent: AgentConfig{
			Auth:              AuthStatic,
			Enabled:           false,
			Stream:            true,
			BaseURL:           DefaultAgentBaseURL,
			Model:             DefaultAgentModel,
			State:             AgentStateOff,
			StatePath:         "/var/lib/gkg/agent-state/agent.db",
			StateMaxMB:        2048,
			StateMinFreeMB:    1024,
			StateHotMB:        64,
			StateRetention:    720 * time.Hour,
			Log:               AgentLogCalls,
			MaxSteps:          6,
			MaxCallsPerStep:   defaultAgentMaxCallsPerStep,
			MaxToolCalls:      defaultAgentMaxToolCalls,
			ParallelTools:     defaultAgentParallelTools,
			AnswerMaxProducts: MaxAnswerProducts,
			TimeoutS:          60,
			ContextBudgetKB:   256,
			CompactTokens:     DefaultAgentCompactTokens,
			SearchProducts:    defaultAgentSearchProducts,
		},
		Ingest: IngestConfig{
			SpoolMaxCount:    1024,
			SpoolMaxBytes:    1 << 30,
			MaxUploadMB:      20,
			MaxURLMB:         10,
			MaxChunks:        2000,
			StoreFloor:       0.15,
			AssertFloor:      0.50,
			ChunkWords:       200,
			OverlapSentences: 1,
			ChunkDedup:       "near",
			JaccardThreshold: 0.85,
			FetchTimeoutS:    30,
			FetchRetries:     3,
			MaxRedirects:     5,
		},
		Labels: LabelsConfig{PresetsDir: "labels"},
		Limits: LimitsConfig{CypherRows: 1000, CypherTimeoutMS: 10000, ReadTimeoutMS: defaultReadTimeoutMS},
	}
}

const (
	removedAgentField = "answer_named_products"
	removedAgentEnv   = "GKG_AGENT_ANSWER_NAMED_PRODUCTS"
	removedAgentError = "agent." + removedAgentField + " / " + removedAgentEnv + " was removed; delete it from the configuration"
)

// Load returns the effective configuration: defaults, then the YAML file at
// path when non-empty, then environment overrides. A non-empty path that
// cannot be read or parsed is an error; an empty document keeps the defaults.
func Load(path string) (Config, error) {
	if _, ok := os.LookupEnv(removedAgentEnv); ok {
		return Config{}, errors.New(removedAgentError)
	}
	cfg := defaults()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("config: read %s: %w", path, err)
		}
		dec := yaml.NewDecoder(strings.NewReader(string(data)))
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
			var fields *yaml.LoadErrors
			if errors.As(err, &fields) {
				for _, field := range fields.Errors {
					if field.Message == "field "+removedAgentField+" not found in type config.AgentConfig" {
						return Config{}, fmt.Errorf("config: parse %s: %s", path, removedAgentError)
					}
				}
			}
			return Config{}, fmt.Errorf("config: parse %s: %w", path, err)
		}
	}
	if err := applyEnv(&cfg, os.LookupEnv); err != nil {
		return Config{}, err
	}
	if _, err := cfg.Ingest.FetchProxyURL(); err != nil {
		return Config{}, err
	}
	if cfg.Ingest.FetchRetries < 0 || cfg.Ingest.FetchRetries > 10 {
		return Config{}, errors.New("config: GKG_INGEST_FETCH_RETRIES must be between 0 and 10")
	}
	if err := cfg.ChunkVectors.validate(); err != nil {
		return Config{}, err
	}
	if err := cfg.ProductText.validate(); err != nil {
		return Config{}, err
	}
	if cfg.Vocabulary.StartupTimeout <= 0 {
		return Config{}, errors.New("config: GKG_VOCABULARY_STARTUP_TIMEOUT must be a positive duration")
	}
	if err := cfg.validateLLM(); err != nil {
		return Config{}, err
	}
	if cfg.Agent.SearchProducts < 1 || cfg.Agent.SearchProducts > 20 {
		return Config{}, errors.New("config: GKG_AGENT_SEARCH_PRODUCTS must be between 1 and 20")
	}
	switch cfg.Agent.State {
	case AgentStateOff, AgentStateMemory, AgentStateSQLite:
	default:
		return Config{}, errors.New("config: GKG_AGENT_STATE must be off, memory or sqlite")
	}
	if cfg.Agent.StateHotMB <= 0 || cfg.Agent.StateHotMB > int(^uint(0)>>1)>>20 {
		return Config{}, errors.New("config: GKG_AGENT_STATE_HOT_MB must be a positive number of MiB")
	}
	if strings.TrimSpace(cfg.Agent.StatePath) == "" {
		return Config{}, errors.New("config: GKG_AGENT_STATE_PATH must be a nonempty file path")
	}
	if cfg.Agent.StateMaxMB <= 0 || int64(cfg.Agent.StateMaxMB) > math.MaxInt64>>20 {
		return Config{}, errors.New("config: GKG_AGENT_STATE_MAX_MB must be a positive number of MiB")
	}
	if cfg.Agent.StateMinFreeMB <= 0 || int64(cfg.Agent.StateMinFreeMB) > math.MaxInt64>>20 {
		return Config{}, errors.New("config: GKG_AGENT_STATE_MIN_FREE_MB must be a positive number of MiB")
	}
	if cfg.Agent.StateRetention <= 0 {
		return Config{}, errors.New("config: GKG_AGENT_STATE_RETENTION must be a positive duration")
	}
	switch cfg.Agent.Log {
	case AgentLogOff, AgentLogCalls, AgentLogFull:
	default:
		return Config{}, errors.New("config: GKG_AGENT_LOG must be off, calls or full")
	}
	if cfg.Agent.AnswerMaxProducts < 1 || cfg.Agent.AnswerMaxProducts > MaxAnswerProducts {
		return Config{}, fmt.Errorf("config: GKG_AGENT_ANSWER_MAX_PRODUCTS must be between 1 and %d", MaxAnswerProducts)
	}
	if cfg.Agent.MaxCallsPerStep < 1 || cfg.Agent.MaxCallsPerStep > maxAgentCallsPerStep {
		return Config{}, fmt.Errorf("config: GKG_AGENT_MAX_CALLS_PER_STEP must be between 1 and %d", maxAgentCallsPerStep)
	}
	if cfg.Agent.MaxToolCalls < 1 {
		return Config{}, errors.New("config: GKG_AGENT_MAX_TOOL_CALLS must be positive")
	}
	if cfg.Agent.CompactTokens < 1 {
		return Config{}, errors.New("config: GKG_AGENT_COMPACT_TOKENS must be positive")
	}
	if cfg.Agent.ContextWindowTokens < 0 {
		return Config{}, errors.New("config: GKG_AGENT_CONTEXT_WINDOW_TOKENS must be nonnegative")
	}
	if cfg.Agent.ParallelTools < 1 || cfg.Agent.ParallelTools > maxAgentParallelTools {
		return Config{}, fmt.Errorf("config: GKG_AGENT_PARALLEL_TOOLS must be between 1 and %d", maxAgentParallelTools)
	}
	if cfg.Ingest.SpoolDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Config{}, fmt.Errorf("config: set GKG_INGEST_SPOOL_DIR: %w", err)
		}
		cfg.Ingest.SpoolDir = filepath.Join(home, ".local", "share", "gkg", "ingest-spool")
	}
	if cfg.Ingest.SpoolMaxCount <= 0 || cfg.Ingest.SpoolMaxBytes <= 0 {
		return Config{}, errors.New("config: GKG_INGEST_SPOOL_MAX_COUNT and GKG_INGEST_SPOOL_MAX_BYTES must be positive")
	}
	if cfg.Extractor.Sidecar.TimeoutS <= 0 || int64(cfg.Extractor.Sidecar.TimeoutS) > math.MaxInt64/1_000_000_000 {
		return Config{}, errors.New("config: GKG_EXTRACTOR_SIDECAR_TIMEOUT_S must be positive and fit a duration")
	}
	cfg.Server.EdgeAssertionKey = os.Getenv("GKG_EDGE_ASSERTION_KEY")
	// Documented exception: the HTTP API key is set with GKG_API_KEY.
	if v, ok := os.LookupEnv("GKG_API_KEY"); ok {
		cfg.Server.APIKey = v
	}
	// Documented exceptions: the embeddings service exports its Function
	// URLs and shared secret as EMBED_*; they map to the Embedder section
	// only for the furls provider and only when non-empty (an empty
	// placeholder must not clobber a GKG_EMBEDDER_* value).
	if cfg.Embedder.Provider == "furls" {
		if v, ok := os.LookupEnv("EMBED_QUERY_FURL"); ok && v != "" {
			cfg.Embedder.QueryFURL = v
		}
		if v, ok := os.LookupEnv("EMBED_PRODUCT_FURL"); ok && v != "" {
			cfg.Embedder.ProductFURL = v
		}
		if v, ok := os.LookupEnv("EMBED_API_KEY"); ok && v != "" {
			cfg.Embedder.APIKey = v
		}
		if v, ok := os.LookupEnv("EMBED_BATCH_SIZE"); ok && v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return Config{}, fmt.Errorf("config: env EMBED_BATCH_SIZE=%q: %w", v, err)
			}
			cfg.Embedder.BatchSize = n
		}
	}
	if strings.TrimSpace(cfg.Converter.OCREngine) == "" {
		return Config{}, errors.New("config: GKG_CONVERTER_OCR_ENGINE must not be empty")
	}
	if cfg.Converter.Mode == "docling" {
		syncWait := cfg.Converter.EffectiveSyncWaitS()
		if syncWait < 6 || syncWait >= cfg.Converter.EffectiveTimeoutS() {
			return Config{}, errors.New("config: effective GKG_CONVERTER_SYNC_WAIT_S must be at least 6 seconds and less than effective GKG_CONVERTER_TIMEOUT_S")
		}
		documentTimeout := cfg.Converter.EffectiveDocumentTimeoutS()
		if documentTimeout < 1 || documentTimeout > syncWait-5 {
			return Config{}, errors.New("config: effective GKG_CONVERTER_DOCUMENT_TIMEOUT_S must be at least 1 second and at least 5 seconds below effective GKG_CONVERTER_SYNC_WAIT_S")
		}
		cfg.Converter.SyncWaitS = syncWait
		cfg.Converter.DocumentTimeoutS = documentTimeout
	}
	mp := cfg.Converter.MaxImageMP
	if mp <= 0 || math.IsNaN(mp) || math.IsInf(mp, 0) || mp >= float64(math.MaxInt64)/1e6 {
		return Config{}, errors.New("config: GKG_CONVERTER_MAX_IMAGE_MP must be positive, finite and fit an int64 pixel count")
	}
	if cfg.Judge.StoreInputs {
		switch cfg.Judge.Mode {
		case "off", "low-confidence", "sample", "all":
		default:
			return Config{}, errors.New("judge.store_inputs needs judge.mode=off, low-confidence, sample or all")
		}
		if cfg.Facts.RequireConfirmation {
			return Config{}, errors.New("judge.store_inputs is incompatible with facts.require_confirmation")
		}
	}
	if cfg.Facts.RequireConfirmation && cfg.Judge.Mode != "all" {
		return Config{}, errors.New("facts.require_confirmation needs judge.mode=all")
	}
	return cfg, nil
}

// applyEnv walks the configuration struct and applies overrides named
// GKG_<SECTION>_<KEY>, mirroring the snake_case yaml keys, e.g.
// GKG_SERVER_ADDR, GKG_EXTRACTOR_OPENAI_BASE_URL.
func applyEnv(cfg *Config, lookup func(string) (string, bool)) error {
	return walkEnv(reflect.ValueOf(cfg).Elem(), "GKG", func(key string) (string, bool) {
		if key == "GKG_CHUNK_VECTORS_MODE" {
			return lookup("GKG_CHUNK_VECTORS")
		}
		val, ok := lookup(key)
		switch key {
		case "GKG_CONVERTER_SYNC_WAIT_S", "GKG_CONVERTER_DOCUMENT_TIMEOUT_S":
			// Compose passes an empty value when the setting is unset.
			return val, ok && val != ""
		}
		// The rollout and rollback settings spell this boolean on and off.
		if key == "GKG_PRODUCT_TEXT_SEARCH" && (val == "on" || val == "off") {
			val = strconv.FormatBool(val == "on")
		}
		return val, ok
	})
}

func walkEnv(v reflect.Value, prefix string, lookup func(string) (string, bool)) error {
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		fv := v.Field(i)
		seg := upperSnake(f.Name)
		if tag, ok := f.Tag.Lookup("yaml"); ok {
			if name := strings.Split(tag, ",")[0]; name != "" && name != "-" {
				seg = strings.ToUpper(name)
			}
		}
		key := prefix + "_" + seg
		if fv.Kind() == reflect.Struct {
			if err := walkEnv(fv, key, lookup); err != nil {
				return err
			}
			continue
		}
		val, ok := lookup(key)
		if !ok {
			continue
		}
		if err := setEnvField(fv, val); err != nil {
			return fmt.Errorf("config: env %s=%q: %w", key, val, err)
		}
	}
	return nil
}

func setEnvField(field reflect.Value, val string) error {
	switch field.Kind() {
	case reflect.Pointer:
		value := reflect.New(field.Type().Elem())
		if err := setEnvField(value.Elem(), val); err != nil {
			return err
		}
		field.Set(value)
	case reflect.String:
		field.SetString(val)
	case reflect.Int:
		n, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		field.SetInt(int64(n))
	case reflect.Int64:
		if field.Type() != reflect.TypeFor[time.Duration]() {
			return fmt.Errorf("unsupported field type %s", field.Type())
		}
		d, err := time.ParseDuration(val)
		if err != nil {
			return err
		}
		field.SetInt(int64(d))
	case reflect.Float64:
		n, err := strconv.ParseFloat(val, 64)
		if err != nil {
			return err
		}
		field.SetFloat(n)
	case reflect.Bool:
		n, err := strconv.ParseBool(val)
		if err != nil {
			return err
		}
		field.SetBool(n)
	case reflect.Slice:
		if field.Type() != reflect.TypeFor[[]string]() {
			return fmt.Errorf("unsupported field type %s", field.Type())
		}
		items := []string{}
		if strings.TrimSpace(val) != "" {
			for item := range strings.SplitSeq(val, ",") {
				item = strings.TrimSpace(item)
				if item == "" {
					return errors.New("list contains an empty item")
				}
				items = append(items, item)
			}
		}
		field.Set(reflect.ValueOf(items))
	default:
		return fmt.Errorf("unsupported field type %s", field.Type())
	}
	return nil
}

func (c ProductTextConfig) validate() error {
	switch {
	case c.SearchTimeout <= 0:
		return errors.New("config: GKG_PRODUCT_TEXT_SEARCH_TIMEOUT must be positive")
	case c.AutoTimeout <= 0:
		return errors.New("config: GKG_PRODUCT_TEXT_AUTO_TIMEOUT must be positive")
	case c.Floor != nil && (math.IsNaN(*c.Floor) || *c.Floor < -1 || *c.Floor > 1):
		return errors.New("config: GKG_PRODUCT_TEXT_FLOOR must be a cosine similarity between -1 and 1")
	case c.Embed != "run" && c.Embed != "pause":
		return errors.New("config: GKG_PRODUCT_TEXT_EMBED must be run or pause")
	case c.EmbedPause < 0:
		return errors.New("config: GKG_PRODUCT_TEXT_EMBED_PAUSE must be non-negative")
	case c.EmbedMaxIngest < 0:
		return errors.New("config: GKG_PRODUCT_TEXT_EMBED_MAX_INGEST must be non-negative")
	case c.MaxVectors <= 0:
		return errors.New("config: GKG_PRODUCT_TEXT_MAX_VECTORS must be positive")
	default:
		return nil
	}
}

// SearchBudget is the total meaning search budget for product-only reads.
func (c ProductTextConfig) SearchBudget() time.Duration {
	if c.SearchTimeout > 0 {
		return c.SearchTimeout
	}
	return defaultProductTextSearchTimeout
}

// AutoBudget is the meaning search budget after the other auto search legs.
func (c ProductTextConfig) AutoBudget() time.Duration {
	if c.AutoTimeout > 0 {
		return c.AutoTimeout
	}
	return defaultProductTextAutoTimeout
}

// SimilarityFloor is also used when a store is opened with a literal Config.
func (c ProductTextConfig) SimilarityFloor() float64 {
	if c.Floor != nil {
		return *c.Floor
	}
	return 0.72
}

// upperSnake converts a Go field name to UPPER_SNAKE_CASE
// (BaseURL -> BASE_URL, APIKey -> API_KEY, MaxUploadMB -> MAX_UPLOAD_MB).
func upperSnake(name string) string {
	var b []byte
	for i := 0; i < len(name); i++ {
		c := name[i]
		if isUpper(c) {
			insert := i > 0 && (isLower(name[i-1]) || isDigit(name[i-1]) ||
				(isUpper(name[i-1]) && i+1 < len(name) && isLower(name[i+1])))
			if insert {
				b = append(b, '_')
			}
		}
		if isLower(c) {
			c -= 'a' - 'A'
		}
		b = append(b, c)
	}
	return string(b)
}

func isUpper(c byte) bool { return c >= 'A' && c <= 'Z' }
func isLower(c byte) bool { return c >= 'a' && c <= 'z' }
func isDigit(c byte) bool { return c >= '0' && c <= '9' }
