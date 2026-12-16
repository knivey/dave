package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/BurntSushi/toml"
	"golang.org/x/exp/rand"
)

var globalRand = rand.New(rand.NewSource(uint64(time.Now().UnixNano())))

var loggerCfg = newLogger("config")

type Config struct {
	Trigger              string
	Quitmsg              string
	Networks             map[string]Network
	Soju                 *SojuConfig `toml:"soju"`
	Services             map[string]Service
	Commands             Commands
	MaxQueueDepth        int `toml:"max_queue_depth"`
	Database             DatabaseConfig
	MCPs                 map[string]MCPConfig `toml:"mcps"`
	TUI                  TUIConfig
	APILog               APILogConfig        `toml:"api_log"`
	IncidentLog          IncidentConfig      `toml:"incident_log"`
	Pastebin             PastebinConfig      `toml:"pastebin"`
	Website              WebsiteConfig       `toml:"website"`
	TemplateVars         map[string]string   `toml:"-"`
	SessionsDisplayLimit int                 `toml:"sessions_display_limit"`
	Notices              NoticesConfig       `toml:"-"`
	HiddenTools          []string            `toml:"hidden_tools"`
	MaxImagePixels       int                 `toml:"maximagepixels"`
	EditImageSize        string              `toml:"editimagesize"`
	EditImageWidth       int                 `toml:"-"`
	EditImageHeight      int                 `toml:"-"`
	TrustedImageHosts    []string            `toml:"trusted_image_hosts"`
	ImagesDir            string              `toml:"images_dir"`
	DisabledBuiltins     []string            `toml:"disabled_builtins"`
	DisabledBuiltinTools []string            `toml:"disabled_builtin_tools"`
	HiddenMCPTools       []string            `toml:"hidden_mcp_tools"`
	HiddenMCPToolSets    []string            `toml:"hidden_mcp_tool_sets"`
	MCPToolSets          map[string][]string `toml:"-"`
	Bans                 BanConfig           `toml:"bans"`
	Compaction           CompactionConfig    `toml:"compaction"`
	MentionSpam          MentionSpamConfig   `toml:"mention_spam"`
	Logging              LoggingConfig       `toml:"logging"`
}

type BanConfig struct {
	MaxDuration     string `toml:"max_duration"`
	DefaultDuration string `toml:"default_duration"`
}

type MentionSpamConfig struct {
	Threshold int `toml:"threshold"`
}

type LoggingConfig struct {
	Enabled                bool          `toml:"enabled"`
	Dir                    string        `toml:"dir"`
	Rotation               string        `toml:"rotation"`
	BufferSize             int           `toml:"buffer_size"`
	BatchSize              int           `toml:"batch_size"`
	FlushInterval          time.Duration `toml:"flush_interval"`
	LogToolsMaxContext     int           `toml:"logtools_max_context"`
	LogToolsDefaultContext *int          `toml:"logtools_default_context"`
}

func (c *LoggingConfig) SetDefaults() {
	if c.Dir == "" {
		c.Dir = "data/logs"
	}
	if c.Rotation == "" {
		c.Rotation = "monthly"
	}
	if c.BufferSize <= 0 {
		c.BufferSize = 10000
	}
	if c.BatchSize <= 0 {
		c.BatchSize = 500
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = 2 * time.Second
	}
}

type PastebinConfig struct {
	URL                  string `toml:"url"`
	APIKey               string `toml:"api_key"`
	PastebinPreviewLines *int   `toml:"pastebin_preview_lines"`
}

// WebsiteConfig points dave at the session-history website (sesssite).
// url is the ONLY knob: set = link long replies to the site instead of
// the pastebin (coexist switch); unset/empty = old pastebin behavior.
type WebsiteConfig struct {
	URL string `toml:"url"`
}

type TUIConfig struct {
	ScrollbackLines int                `toml:"scrollback_lines"`
	Scrollbar       TUIScrollbarConfig `toml:"scrollbar"`
}

type TUIScrollbarConfig struct {
	Visible         *bool  `toml:"visible"`
	ShowAlways      *bool  `toml:"show_always"`
	Color           string `toml:"color"`
	BackgroundColor string `toml:"background_color"`
	TrackColor      string `toml:"track_color"`
	Width           int    `toml:"width"`
}

type ChannelConfig struct {
	Key                  string `toml:"key"`
	Pastebin             bool   `toml:"pastebin"`
	MaxLines             int    `toml:"max_lines"`
	PastebinPreviewLines *int   `toml:"pastebin_preview_lines"`
	AutoRejoin           *bool  `toml:"auto_rejoin"`
}

func (c ChannelConfig) GetMaxLines() int {
	if c.MaxLines <= 0 {
		return 5
	}
	return c.MaxLines
}

func (c ChannelConfig) GetPastebinPreviewLines(pastebinCfg PastebinConfig) int {
	maxLines := c.GetMaxLines()
	var value int
	var isSet bool

	if c.PastebinPreviewLines != nil {
		value = *c.PastebinPreviewLines
		isSet = true
	} else if pastebinCfg.PastebinPreviewLines != nil {
		value = *pastebinCfg.PastebinPreviewLines
		isSet = true
	}

	if !isSet {
		value = 3
	}

	if value < 0 {
		return 0
	}
	if value >= maxLines {
		return maxLines - 1
	}
	return value
}

// websiteURL returns the configured session-site base URL (no trailing
// slash), or "" when unset.
func websiteURL() string {
	var u string
	readConfig(func() { u = config.Website.URL })
	return strings.TrimRight(u, "/")
}

type SASLConfig struct {
	User string `toml:"user"`
	Pass string `toml:"pass"`
}

type Network struct {
	Name             string
	Nick             string
	User             string `toml:"user"`
	RealName         string `toml:"real_name"`
	Servers          []Server
	nextServer       int
	Channels         map[string]ChannelConfig
	Enabled          *bool
	Throttle         time.Duration
	ReconnectDelay   *time.Duration `toml:"reconnect_delay"`
	Trigger          string
	Quitmsg          string
	Bouncer          *bool          `toml:"bouncer"`
	ConnectCommands  []string       `toml:"connect_commands"`
	SASL             *SASLConfig    `toml:"sasl"`
	DisabledCommands []string       `toml:"disabled_commands"`
	AutoRejoin       *bool          `toml:"auto_rejoin"`
	AutoRejoinDelay  *time.Duration `toml:"auto_rejoin_delay"`
	Casemapping      string         `toml:"-"`
}

func (n *Network) GetChannelConfig(channel string) ChannelConfig {
	if n.Channels == nil {
		return ChannelConfig{}
	}
	cm := n.Casemapping
	if cm == "" {
		cm = "rfc1459"
	}
	normalized := normalizeIRC(channel, cm)
	if cfg, ok := n.Channels[normalized]; ok {
		return cfg
	}
	for k, v := range n.Channels {
		if normalizeIRC(k, cm) == normalized {
			return v
		}
	}
	return ChannelConfig{}
}

func (n *Network) IsEnabled() bool {
	if n.Enabled == nil {
		return true
	}
	return *n.Enabled
}

// IsBouncer reports whether this network dials the [soju] bouncer instead of
// its own server list. Nil = false (direct). Value receiver so callers can
// invoke it directly on map values (Networks is map[string]Network).
func (n Network) IsBouncer() bool {
	return n.Bouncer != nil && *n.Bouncer
}

// shouldAutoRejoin reports whether the bot should automatically rejoin a
// channel after being kicked. A per-channel setting (ChannelConfig.AutoRejoin)
// takes precedence, then the network-level setting, then the default (true).
func shouldAutoRejoin(net *Network, chCfg ChannelConfig) bool {
	if chCfg.AutoRejoin != nil {
		return *chCfg.AutoRejoin
	}
	if net.AutoRejoin != nil {
		return *net.AutoRejoin
	}
	return true
}

// autoRejoinDelay returns the delay before auto-rejoining after a kick, using
// the network-level setting and defaulting to 3s when unset.
func autoRejoinDelay(net *Network) time.Duration {
	if net.AutoRejoinDelay != nil {
		return *net.AutoRejoinDelay
	}
	return 3 * time.Second
}

// SojuConfig is the root-level soju bouncer connection block. Networks opt in
// per-network with bouncer = true; with no opt-ins the section is inert
// (byte-identical direct behavior). Spec:
// docs/superpowers/specs/2026-11-16-soju-bouncer-support-design.md.
type SojuConfig struct {
	Host               string `toml:"host"`
	Port               int    `toml:"port"`
	Ssl                *bool  `toml:"ssl"`
	InsecureSkipVerify bool   `toml:"insecure_skip_verify"`
	User               string `toml:"user"`
	Pass               string `toml:"pass"`
	ForceReconcile     bool   `toml:"force_reconcile"`
}

// DialPort returns the bouncer IRC-over-TLS port, defaulting to 6697.
func (s *SojuConfig) DialPort() int {
	if s.Port == 0 {
		return 6697
	}
	return s.Port
}

// UseTLS defaults to true — plain-text to a remote bouncer would leak the
// SASL credentials dave sends it.
func (s *SojuConfig) UseTLS() bool {
	if s.Ssl == nil {
		return true
	}
	return *s.Ssl
}

// BouncerDial holds the resolved [soju] connection parameters for one
// network. The downstream SASL username encodes the soju network (soju's
// legacy per-network connection mode) and a per-client buffer name so dave's
// backlog position is its own.
type BouncerDial struct {
	Host               string
	Port               int
	Ssl                bool
	InsecureSkipVerify bool
	SASLUser           string
	SASLPass           string
}

// BouncerDial returns nil for direct-mode networks (or when soju is not
// configured) — callers must treat nil as "dial the server list as today".
func (n *Network) BouncerDial(soju *SojuConfig) *BouncerDial {
	if !n.IsBouncer() || soju == nil {
		return nil
	}
	return &BouncerDial{
		Host:               soju.Host,
		Port:               soju.DialPort(),
		Ssl:                soju.UseTLS(),
		InsecureSkipVerify: soju.InsecureSkipVerify,
		SASLUser:           soju.User + "/" + n.Name + "@bot",
		SASLPass:           soju.Pass,
	}
}

type Server struct {
	Host               string `toml:"host"`
	Port               int    `toml:"port"`
	Pass               string `toml:"pass"`
	Ssl                bool   `toml:"ssl"`
	InsecureSkipVerify bool   `toml:"insecure_skip_verify"`
}

type Commands struct {
	Completions map[string]AIConfig
	Chats       map[string]AIConfig
	Tools       map[string]MCPCommandConfig
	Generators  map[string]GeneratorConfig
	// Disabled records the canonical names AND aliases of every command
	// dropped at load time via `disabled = true`. It exists so
	// validateNetworkDisabledCommands can exempt those names: a network's
	// disabled_commands entry naming a globally-disabled command is
	// redundant, not a mistake, and must not fail the load.
	Disabled map[string]bool
}

type MCPCommandConfig struct {
	Name           string
	MCP            string         `toml:"mcp"`
	Tool           string         `toml:"tool"`
	Arg            string         `toml:"arg"`
	Args           map[string]any `toml:"args"`
	Timeout        time.Duration  `toml:"timeout"`
	SkipBusy       bool           `toml:"skipbusy"`
	Description    string
	Sync           bool   `toml:"sync"`
	AsyncTool      string `toml:"async_tool"`
	OutputTemplate string `toml:"template"`
	outputTmpl     *template.Template
}

// GeneratorConfig is a one-shot agentic command (spec
// docs/superpowers/specs/2026-10-09-generators-tool-driven-design.md,
// which supersedes the retrieval/output model of the v1
// 2026-10-09-generators-design.md; its config/registration/dispatch model
// is unchanged and still binding): an AIConfig plus a default
// instruction, an optional channel-log query tool ([name.log] configures
// query_channel_logs — the model retrieves its own windows under
// host-side caps), and an optional respond tool (respond_tool: the model
// submits its final answer through it and the turn ends there; when
// false, or the model finishes with plain text, the final no-tool-call
// reply is auto-sent). Optional-args dispatch (bare or with-args) is
// granted to log-fed generators (the model defaults the window via the
// tool) AND to generators with a configured prompt (the prompt is the
// bare invocation's instruction); with neither Log nor Prompt, args are
// required. BurntSushi decodes the embedded AIConfig
// fields at the parent level and [name.log] into Log.
type GeneratorConfig struct {
	AIConfig
	Prompt      string        `toml:"prompt"`
	Log         *LogQuerySpec `toml:"log"`
	RespondTool bool          `toml:"respond_tool"`
}

func (c MCPCommandConfig) GetAsyncTool() string {
	if c.AsyncTool != "" {
		return c.AsyncTool
	}
	return c.Tool + "_async"
}

type AIConfig struct {
	Name                string //gets set to key name
	Service             string
	Model               string
	Aliases             []string `toml:"aliases"`
	System              string
	SystemTmpl          *template.Template `json:"-"`
	Streaming           bool
	MaxTokens           int `toml:"maxtokens"`
	MaxCompletionTokens int `toml:"maxcompletiontokens"`
	Temperature         float32
	RenderMarkdown      bool   `toml:"rendermarkdown"`
	DetectImages        bool   `toml:"detectimages"`
	MaxImages           int    `toml:"maximages"`
	MaxContextImages    int    `toml:"maxcontextimages"`
	ImageFormat         string `toml:"imageformat"`
	ImageQuality        int    `toml:"imagequality"`
	MaxImageSize        string `toml:"maximagesize"`
	MaxImageWidth       int    `toml:"-"`
	MaxImageHeight      int    `toml:"-"`
	Description         string
	MCPs                []string       `toml:"mcps"`
	TopP                float32        `toml:"topp"`
	Stop                []string       `toml:"stop"`
	PresencePenalty     float32        `toml:"presencepenalty"`
	FrequencyPenalty    float32        `toml:"frequencypenalty"`
	ParallelToolCalls   *bool          `toml:"paralleltoolcalls"`
	ReasoningEffort     string         `toml:"reasoningeffort"`
	ReasoningSummary    string         `toml:"reasoningsummary"`
	ServiceTier         string         `toml:"servicetier"`
	Verbosity           string         `toml:"verbosity"`
	ChatTemplateKwargs  map[string]any `toml:"chat_template_kwargs"`
	ExtraBody           map[string]any `toml:"extra_body"`
	Timeout             time.Duration  `toml:"timeout"`
	StreamTimeout       time.Duration  `toml:"streamtimeout"`
	ToolVerbose         *bool          `toml:"toolverbose"`
	ResponsesAPI        bool           `toml:"responses_api"`
	PreviousResponseID  bool           `toml:"previous_response_id"`
	NeedsUserSuffix     *bool          `toml:"needsusersuffix"`       // guidance Knob 2: tri-state, nil = auto (anthropic/)
	InjectionRole       string         `toml:"injection_role"`        // guidance Knob 1: system (default) | developer | user
	AsyncResultDelivery string         `toml:"async_result_delivery"` // async results: "message" (default) | "tool" round-trip
	// ReasoningReplay controls reasoning history replay: "off" | "tool_calls"
	// (default) | "always". See reasoningreplay.go for the gemma4-derived
	// semantics and the per-provider wire contracts.
	ReasoningReplay string `toml:"reasoningreplay"`
	// ReasoningReplayFormat controls the WIRE FORM eligible rows replay
	// in: "text" (default, reasoning_content string — the llama.cpp /
	// DeepSeek / OpenRouter-alias dialect) | "details" (the exact
	// reasoning_details array / reasoning items as captured, OpenRouter's
	// preserving-reasoning contract). Orthogonal to ReasoningReplay (which
	// decides WHICH rows); see reasoningreplay.go.
	ReasoningReplayFormat string `toml:"reasoningreplayformat"`
	// ContextWindow is the model's context-window size in tokens for
	// THIS command's model — compaction budgeting varies per model more
	// than per service, so the command can override the service value.
	// 0 = unset; resolved command > service > [compaction] context_window
	// by effectiveContextWindow (no ApplyDefaults cascade, so the source
	// stays attributable in logs).
	ContextWindow int    `toml:"context_window"`
	APIUser       string `toml:"api_user"`
	RetryOnEmpty  *int   `toml:"retry_on_empty"`
	LoadNotice    *bool  `toml:"load_notice"`
	// BBCode enables the BBCode→IRC output translator (see bbcode.go):
	// the model is instructed to emit BBCode tags and emission converts
	// them to IRC codes, before the markdown renderer. Storage stays
	// raw. Opt-in: cascade command > service > false.
	BBCode *bool `toml:"bbcode"`
	// LogTools offers the IRC-log tools (query_channel_logs,
	// search_channel_logs) on this command's non-generator turns. Opt-in:
	// cascade command > service > false, materialized in ApplyDefaults like
	// BBCode. Effective only while [logging] is enabled (logToolsAvailable).
	LogTools *bool `toml:"logtools"`
	// Chat-turn log-tool limits (spec 2026-12-14-irc-log-search-design.md
	// §8): the per-call result budget (tokens), the hard caps on the search
	// tool's limit/context arguments, and the transcript tool's default
	// window. Cascade command > service > default; negatives and an
	// unparseable window are load errors (validateLogToolsKnobs).
	LogToolsMaxTokens      int    `toml:"logtools_max_tokens"`
	LogToolsMaxResults     int    `toml:"logtools_max_results"`
	LogToolsMaxContext     int    `toml:"logtools_max_context"`
	LogToolsDefaultContext *int   `toml:"logtools_default_context"`
	LogToolsWindow         string `toml:"logtools_window"`
	// PrefixCache selects the prefix-cache-friendly compaction summarizer
	// request (see callSummarizerPrefix). Tri-state so false can opt out:
	// cascade command > service > [compaction] prefix_cache, resolved at
	// call time by prefixCacheEnabled (no ApplyDefaults fold, like
	// context_window).
	PrefixCache *bool `toml:"prefix_cache"`
	// Disabled drops the command at load time (default false): the entry
	// is removed before validation and registration, so it never
	// dispatches, never appears in help, and may reference a removed
	// service or carry a broken template without blocking startup —
	// keeping the config block around while inert is the point.
	Disabled             bool               `toml:"disabled"`
	DisabledBuiltinTools []string           `toml:"disabled_builtin_tools"`
	HiddenMCPTools       []string           `toml:"hidden_mcp_tools"`
	HiddenMCPToolSets    []string           `toml:"hidden_mcp_tool_sets"`
	apiUserTmpl          *template.Template `json:"-"`
}

type Service struct {
	Key                    string
	Type                   string // "openai" (default) or "llama"
	MaxTokens              int    `toml:"maxtokens"`
	MaxCompletionTokens    int    `toml:"maxcompletiontokens"`
	BaseURL                string
	Temperature            float32
	ImageFormat            string        `toml:"imageformat"`
	ImageQuality           int           `toml:"imagequality"`
	MaxImageSize           string        `toml:"maximagesize"`
	Timeout                time.Duration `toml:"timeout"`
	StreamTimeout          time.Duration `toml:"streamtimeout"`
	ToolVerbose            *bool         `toml:"toolverbose"`
	ParallelToolCalls      *bool         `toml:"paralleltoolcalls"`
	Parallel               int           `toml:"parallel"`
	ModelsMax              int           `toml:"models_max"`
	APIUser                string        `toml:"api_user"`
	LoadNotice             *bool         `toml:"load_notice"`
	BBCode                 *bool         `toml:"bbcode"`                   // output filter: translate BBCode tags to IRC codes
	PrefixCache            *bool         `toml:"prefix_cache"`             // compaction summarizer shape: nil = inherit [compaction] prefix_cache (see AIConfig.PrefixCache)
	LogTools               *bool         `toml:"logtools"`                 // IRC log tools on chat turns — see the AIConfig fields
	LogToolsMaxTokens      int           `toml:"logtools_max_tokens"`      // logtools: per-call result token budget (cascades)
	LogToolsMaxResults     int           `toml:"logtools_max_results"`     // logtools: cap on search_channel_logs' limit (cascades)
	LogToolsMaxContext     int           `toml:"logtools_max_context"`     // logtools: cap on search_channel_logs' context (cascades)
	LogToolsDefaultContext *int          `toml:"logtools_default_context"` // logtools: default context lines when the model omits `context` (cascades)
	LogToolsWindow         string        `toml:"logtools_window"`          // logtools: query_channel_logs' default window (cascades)
	NeedsUserSuffix        *bool         `toml:"needsusersuffix"`          // guidance Knob 2: tri-state, nil = auto (anthropic/)
	InjectionRole          string        `toml:"injection_role"`           // guidance Knob 1: system (default) | developer | user
	AsyncResultDelivery    string        `toml:"async_result_delivery"`    // async results: "message" (default) | "tool" round-trip
	ReasoningReplay        string        `toml:"reasoningreplay"`          // reasoning history replay: "off" | "tool_calls" (default) | "always"
	ReasoningReplayFormat  string        `toml:"reasoningreplayformat"`    // replay wire form: "text" (default) | "details" — see chats.toml
	DisabledBuiltinTools   []string      `toml:"disabled_builtin_tools"`
	HiddenMCPTools         []string      `toml:"hidden_mcp_tools"`
	HiddenMCPToolSets      []string      `toml:"hidden_mcp_tool_sets"`
	// ContextWindow is the model's context-window size in tokens, used by
	// auto-compaction thresholding (see ShouldAutoCompact). 0 = not set,
	// fall back to [compaction] context_window.
	ContextWindow int `toml:"context_window"`
}

type MCPConfig struct {
	Transport string            `toml:"transport"` // "stdio", "http", or "sse"
	Command   string            `toml:"command"`
	Args      []string          `toml:"args"`
	Env       []string          `toml:"env"`
	URL       string            `toml:"url"`
	Timeout   time.Duration     `toml:"timeout"`
	KeepAlive time.Duration     `toml:"keepalive"` // ping interval for liveness; default 30s for http, 0 for stdio
	Headers   map[string]string `toml:"headers"`
}

type SystemPromptData struct {
	Nick      string
	BotNick   string
	Channel   string
	Network   string
	ChanNicks string
	Date      string
	// Now is the current server-local time, weekday + date + clock
	// (e.g. "Monday 2006-01-02 15:04") — the grounding models use to
	// resolve relative date/time language ("yesterday", "last Tuesday
	// evening", "since this morning") into concrete times, e.g. the
	// query_channel_logs from/to range arguments.
	Now string
	// AsyncResultRole is the wire role background-job results will be
	// delivered under (guidance Knob 1: "system" default, "developer",
	// "user") — lets system templates tell the model the truth about
	// what to expect: {{if eq .AsyncResultRole "user"}}a user
	// message{{else}}a system message{{end}}.
	AsyncResultRole string
	// SessionID is the DB session id. Only meaningful in api_user templates,
	// which render per-request once the session exists; system-prompt
	// templates render before session creation and always see 0.
	SessionID int64
	Vars      map[string]string
}

func validateTemplate(tmpl *template.Template) error {
	dummy := SystemPromptData{Nick: "dummy", BotNick: "dummy", Channel: "dummy", Network: "dummy", ChanNicks: `["dummy1","dummy2"]`, Date: "2025-01-01", Now: "Wednesday 2025-01-01 12:00", AsyncResultRole: RoleSystem, SessionID: 42, Vars: map[string]string{"example": "test"}}
	var buf strings.Builder
	return tmpl.Execute(&buf, dummy)
}

func (cfg *AIConfig) ApplyDefaults(service Service) {
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = service.MaxTokens
	}
	if cfg.MaxCompletionTokens == 0 {
		cfg.MaxCompletionTokens = service.MaxCompletionTokens
	}
	if cfg.Temperature == 0 {
		cfg.Temperature = service.Temperature
	}
	if cfg.MaxImages == 0 {
		cfg.MaxImages = 5
	}
	if cfg.MaxContextImages == 0 {
		cfg.MaxContextImages = 5
	}
	if cfg.ImageFormat == "" {
		cfg.ImageFormat = service.ImageFormat
		if cfg.ImageFormat == "" {
			cfg.ImageFormat = "jpg"
		}
	}
	if cfg.ImageQuality == 0 {
		cfg.ImageQuality = service.ImageQuality
		if cfg.ImageQuality == 0 {
			cfg.ImageQuality = 75
		}
	}
	if cfg.MaxImageSize == "" {
		cfg.MaxImageSize = service.MaxImageSize
		if cfg.MaxImageSize == "" {
			cfg.MaxImageSize = "1024x1024"
		}
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = service.Timeout
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 60 * time.Second
	}
	if cfg.StreamTimeout == 0 {
		cfg.StreamTimeout = service.StreamTimeout
	}
	if cfg.StreamTimeout == 0 {
		cfg.StreamTimeout = cfg.Timeout
	}
	if cfg.ToolVerbose == nil {
		cfg.ToolVerbose = service.ToolVerbose
	}
	if cfg.ParallelToolCalls == nil {
		cfg.ParallelToolCalls = service.ParallelToolCalls
	}
	if cfg.ParallelToolCalls == nil {
		defaultTrue := true
		cfg.ParallelToolCalls = &defaultTrue
	}
	if cfg.APIUser == "" {
		cfg.APIUser = service.APIUser
	}
	if cfg.RetryOnEmpty == nil {
		defaultRetry := 1
		cfg.RetryOnEmpty = &defaultRetry
	}
	// load_notice cascade: command > service > (type == "llama"). llama-type
	// services (llama-server built-in router, llama-swap) get the pre-turn
	// model-load probe by default; load_notice = false opts out, and
	// load_notice = true opts IN for any other service type.
	if cfg.LoadNotice == nil {
		cfg.LoadNotice = service.LoadNotice
	}
	if cfg.LoadNotice == nil {
		v := service.Type == "llama"
		cfg.LoadNotice = &v
	}
	// bbcode cascade: command > service > false (opt-in). Materialized so
	// bbcodeEnabled can read it without nil checks.
	if cfg.BBCode == nil {
		cfg.BBCode = service.BBCode
	}
	if cfg.BBCode == nil {
		v := false
		cfg.BBCode = &v
	}
	// Guidance knobs (see docs/superpowers/specs/
	// 2026-10-08-guidance-injection-role-design.md). Knob 1 materializes
	// its default here like load_notice; Knob 2 deliberately stays nil
	// when unset because its default depends on the model (anthropic/
	// auto-detection) and is resolved at call time by needsUserSuffix.
	if cfg.InjectionRole == "" {
		cfg.InjectionRole = service.InjectionRole
	}
	if cfg.InjectionRole == "" {
		cfg.InjectionRole = RoleSystem
	}
	if cfg.NeedsUserSuffix == nil {
		cfg.NeedsUserSuffix = service.NeedsUserSuffix
	}
	// Async result delivery mode (spec addendum): command > service >
	// "message". Invalid values are rejected at load; the empty-string
	// fallback here only fills the default.
	if cfg.AsyncResultDelivery == "" {
		cfg.AsyncResultDelivery = service.AsyncResultDelivery
	}
	if cfg.AsyncResultDelivery == "" {
		cfg.AsyncResultDelivery = asyncDeliveryMessage
	}
	// Reasoning history replay (see reasoningreplay.go for the semantics
	// and the per-provider contracts it is pinned to): command > service >
	// "tool_calls". "off" at any level opts that level out of the default.
	if cfg.ReasoningReplay == "" {
		cfg.ReasoningReplay = service.ReasoningReplay
	}
	if cfg.ReasoningReplay == "" {
		cfg.ReasoningReplay = ReasoningReplayToolCalls
	}
	// Replay wire form (reasoningreplay.go): command > service > "text".
	// "text" is byte-identical to the pre-knob behavior — "details" is the
	// opt-in exact-replay dialect for services that accept it (OpenRouter).
	if cfg.ReasoningReplayFormat == "" {
		cfg.ReasoningReplayFormat = service.ReasoningReplayFormat
	}
	if cfg.ReasoningReplayFormat == "" {
		cfg.ReasoningReplayFormat = ReasoningReplayFormatText
	}
	if cfg.DisabledBuiltinTools == nil {
		cfg.DisabledBuiltinTools = service.DisabledBuiltinTools
	}
	if cfg.HiddenMCPTools == nil {
		cfg.HiddenMCPTools = service.HiddenMCPTools
	}
	if cfg.HiddenMCPToolSets == nil {
		cfg.HiddenMCPToolSets = service.HiddenMCPToolSets
	}
	// IRC log tools on chat turns (spec 2026-12-14-irc-log-search-design.md
	// §8): command > service > defaults, materialized like bbcode — EXCEPT
	// the two context knobs, which have a third, ROOT level (see below).
	if cfg.LogTools == nil {
		cfg.LogTools = service.LogTools
	}
	if cfg.LogTools == nil {
		v := false
		cfg.LogTools = &v
	}
	// The `<= 0 → default` fallbacks on the three logtools_* values below
	// are DELIBERATELY duplicated in logToolsSettingsFor (this file): this
	// method materializes loaded configs, that one re-defaults hand-built
	// configs whose ApplyDefaults never ran — neither copy covers the
	// other's callers. Do not "de-duplicate" them.
	if cfg.LogToolsMaxTokens == 0 {
		cfg.LogToolsMaxTokens = service.LogToolsMaxTokens
	}
	if cfg.LogToolsMaxTokens <= 0 {
		cfg.LogToolsMaxTokens = defaultLogToolsMaxTokens
	}
	if cfg.LogToolsMaxResults == 0 {
		cfg.LogToolsMaxResults = service.LogToolsMaxResults
	}
	if cfg.LogToolsMaxResults <= 0 {
		cfg.LogToolsMaxResults = defaultLogToolsMaxResults
	}
	// The two CONTEXT knobs stop at the service level and stay UNSET (0 /
	// nil) when neither it nor the command has a value — never the built-in.
	// Their cascade has a ROOT level, [logging] in config.toml, which this
	// method cannot see, for two reasons: at startup it runs inside
	// loadConfigDir, before the loaded config is installed as the live one;
	// and on /reload it runs under the config WRITE lock (reloadAll holds it
	// across loadReloadableDir), so it must not take a read lock either.
	// Baking the built-in in here would make a root value unreachable, so
	// logToolsSettingsFor resolves root > built-in (the effectiveContextWindow
	// precedent). A negative hand-built value reads as unset at either level.
	// CONSEQUENCE: a loaded config may carry 0 / nil here — these two knobs
	// are only ever read through logToolsSettingsFor.
	if cfg.LogToolsMaxContext == 0 {
		cfg.LogToolsMaxContext = service.LogToolsMaxContext
	}
	if cfg.LogToolsMaxContext < 0 {
		cfg.LogToolsMaxContext = 0
	}
	if cfg.LogToolsDefaultContext == nil && service.LogToolsDefaultContext != nil && *service.LogToolsDefaultContext >= 0 {
		d := *service.LogToolsDefaultContext // the command gets its own copy
		cfg.LogToolsDefaultContext = &d
	}
	if cfg.LogToolsDefaultContext != nil && *cfg.LogToolsDefaultContext < 0 {
		cfg.LogToolsDefaultContext = nil
	}
	if cfg.LogToolsWindow == "" {
		cfg.LogToolsWindow = service.LogToolsWindow
	}
	if cfg.LogToolsWindow == "" {
		cfg.LogToolsWindow = defaultLogToolsWindow
	}
}

func (cfg *AIConfig) resolveHiddenMCPTools(sets map[string][]string) []string {
	return resolveHiddenMCPToolsFrom(sets, cfg.HiddenMCPTools, cfg.HiddenMCPToolSets)
}

func resolveHiddenMCPToolsFrom(sets map[string][]string, tools []string, setNames []string) []string {
	seen := make(map[string]struct{})
	var result []string
	for _, name := range setNames {
		if toolList, ok := sets[name]; ok {
			for _, t := range toolList {
				if _, ok := seen[t]; !ok {
					seen[t] = struct{}{}
					result = append(result, t)
				}
			}
		}
	}
	for _, t := range tools {
		if _, ok := seen[t]; !ok {
			seen[t] = struct{}{}
			result = append(result, t)
		}
	}
	return result
}

// IRC log tools on chat turns (spec 2026-12-14-irc-log-search-design.md §8).

const (
	defaultLogToolsMaxTokens  = 4000
	defaultLogToolsMaxResults = 50
	defaultLogToolsMaxContext = 50
	// defaultLogToolsDefaultContext is how many context lines
	// search_channel_logs returns around each match when the model omits
	// `context` and nothing in the cascade sets logtools_default_context.
	defaultLogToolsDefaultContext = 10
	defaultLogToolsWindow         = "1h"
)

// logToolsEnabled reads the materialized opt-in (false for hand-built
// configs whose ApplyDefaults never ran).
func logToolsEnabled(cfg AIConfig) bool {
	return cfg.LogTools != nil && *cfg.LogTools
}

// logToolsAvailable reports whether the log tools are offered for cfg:
// opted in AND [logging] enabled — there is nothing to search otherwise.
func logToolsAvailable(cfg AIConfig) bool {
	if !logToolsEnabled(cfg) {
		return false
	}
	enabled := false
	readConfig(func() { enabled = config.Logging.Enabled })
	return enabled
}

// logToolsSettings is the effective chat-turn configuration of the log tools.
// DefaultContext is the configured default for the model's `context`
// argument (0 = none); the default the model actually gets is
// EffectiveDefaultContext, which never exceeds MaxContext.
type logToolsSettings struct {
	MaxTokens, MaxResults, MaxContext int
	DefaultContext                    int
	Window                            string
}

// EffectiveDefaultContext is the number of context lines used when the model
// omits `context`: the configured default, never more than the cap. (A
// default above the cap is capped SILENTLY — the model asked for nothing.)
func (s logToolsSettings) EffectiveDefaultContext() int {
	if s.DefaultContext > s.MaxContext {
		return s.MaxContext
	}
	return s.DefaultContext
}

// logToolsSettingsFor resolves cfg's settings: the command and service
// levels are already materialized in cfg by ApplyDefaults; the two context
// knobs then fall back to the ROOT level — [logging] in config.toml — and
// everything falls back to the built-ins (hand-built configs that skipped
// ApplyDefaults).
//
// DESIGN NOTE — the root arm is read from the LIVE config, under readConfig,
// rather than folded in at load: ApplyDefaults runs inside loadConfigDir
// before the loaded config is installed, and under the config WRITE lock on
// /reload (reloadAll holds it across loadReloadableDir), so it can neither
// see [logging] nor take a read lock there; and config.toml is not reloaded
// by /reload (restart only), so a use-time read can never splice two
// generations — the same shape effectiveContextWindow uses for [compaction]
// context_window. Both production callers invoke this AFTER logToolsAvailable
// returns, never inside its readConfig.
//
// The `<= 0 → default` fallbacks below DELIBERATELY duplicate the ones in
// (*AIConfig).ApplyDefaults: the defensive contract for hand-built configs,
// which never pass through that method. Do not "de-duplicate" them. A
// negative value reads as unset at every level.
func logToolsSettingsFor(cfg AIConfig) logToolsSettings {
	s := logToolsSettings{
		MaxTokens:      cfg.LogToolsMaxTokens,
		MaxResults:     cfg.LogToolsMaxResults,
		MaxContext:     cfg.LogToolsMaxContext,
		DefaultContext: logToolsDefaultContextValue(cfg.LogToolsDefaultContext),
		Window:         cfg.LogToolsWindow,
	}
	readConfig(func() {
		if s.MaxContext <= 0 {
			s.MaxContext = config.Logging.LogToolsMaxContext
		}
		if s.DefaultContext < 0 {
			s.DefaultContext = logToolsDefaultContextValue(config.Logging.LogToolsDefaultContext)
		}
	})
	if s.MaxTokens <= 0 {
		s.MaxTokens = defaultLogToolsMaxTokens
	}
	if s.MaxResults <= 0 {
		s.MaxResults = defaultLogToolsMaxResults
	}
	if s.MaxContext <= 0 {
		s.MaxContext = defaultLogToolsMaxContext
	}
	if s.DefaultContext < 0 {
		s.DefaultContext = defaultLogToolsDefaultContext
	}
	if s.Window == "" {
		s.Window = defaultLogToolsWindow
	}
	return s
}

// logToolsDefaultContextValue reads one logtools_default_context level for
// the resolver: nil is unset, 0 is OFF (a value), and a negative — which the
// loader rejects — reads as unset (the hand-built defensive contract). The
// resolver uses -1 for "unset".
func logToolsDefaultContextValue(p *int) int {
	if p == nil || *p < 0 {
		return -1
	}
	return *p
}

// logToolsLoggingMismatch reports a command that opts into the log tools
// while [logging] is disabled — load-time WARN material (the tools stay
// configured but are never offered).
func logToolsLoggingMismatch(cfg AIConfig, loggingEnabled bool) bool {
	return logToolsEnabled(cfg) && !loggingEnabled
}

// validateLogToolsContextKnobs rejects negative values for the two context
// knobs at whichever level `where` names. A zero cap means unset (inherits);
// the default is a pointer — nil is unset, 0 is OFF, and only a negative is
// an error. validateLogToolsKnobs calls it for a command or service and
// loadConfigDir for the root [logging].
func validateLogToolsContextKnobs(maxContext int, defaultContext *int, where string) error {
	if maxContext < 0 {
		return fmt.Errorf("%s logtools_max_context must be positive (got %d)", where, maxContext)
	}
	if defaultContext != nil && *defaultContext < 0 {
		return fmt.Errorf("%s logtools_default_context must be zero or positive (got %d)", where, *defaultContext)
	}
	return nil
}

// validateLogToolsKnobs rejects negative caps and an unparseable window; a
// zero int or empty window means unset (takes the cascade/default). where
// names the config location for the error message.
func validateLogToolsKnobs(maxTokens, maxResults, maxContext int, defaultContext *int, window, where string) error {
	if maxTokens < 0 {
		return fmt.Errorf("%s logtools_max_tokens must be positive (got %d)", where, maxTokens)
	}
	if maxResults < 0 {
		return fmt.Errorf("%s logtools_max_results must be positive (got %d)", where, maxResults)
	}
	if err := validateLogToolsContextKnobs(maxContext, defaultContext, where); err != nil {
		return err
	}
	if window != "" {
		if _, ok := parseWindowDuration(window); !ok {
			return fmt.Errorf("%s logtools_window %q is not a duration (expected e.g. \"1h\", \"30m\", \"2d\")", where, window)
		}
	}
	return nil
}

func isMCPToolHidden(toolName, serverName string, hidden []string) bool {
	for _, h := range hidden {
		if h == toolName {
			return true
		}
		if idx := strings.Index(h, "."); idx >= 0 {
			if h[:idx] == serverName && h[idx+1:] == toolName {
				return true
			}
		}
	}
	return false
}

func (cfg AIConfig) MarshalJSON() ([]byte, error) {
	type Alias AIConfig
	return json.Marshal(Alias(cfg))
}

func (cfg *AIConfig) UnmarshalJSON(data []byte) error {
	type Alias AIConfig
	aux := &struct {
		*Alias
	}{
		Alias: (*Alias)(cfg),
	}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}

	return nil
}

func validateNetworkDisabledCommands(config *Config) error {
	known := make(map[string]bool)
	aliasToCanonical := make(map[string]string)

	for _, name := range builtinCommandNames {
		known[name] = true
	}
	for name, c := range config.Commands.Completions {
		known[name] = true
		for _, alias := range c.Aliases {
			aliasToCanonical[alias] = name
		}
	}
	for name, c := range config.Commands.Chats {
		known[name] = true
		for _, alias := range c.Aliases {
			aliasToCanonical[alias] = name
		}
	}
	// Generators belong here too: the runtime dispatcher applies
	// isNetworkCommandDisabled to every config command kind, so a live
	// generator name in disabled_commands is meaningful config, not a
	// mistake — the validator's known set must match what dispatch
	// honors (this was missing when generators landed).
	for name, c := range config.Commands.Generators {
		known[name] = true
		for _, alias := range c.AIConfig.Aliases {
			aliasToCanonical[alias] = name
		}
	}
	for name := range config.Commands.Tools {
		known[name] = true
	}

	for netName, network := range config.Networks {
		for _, cmd := range network.DisabledCommands {
			// A globally-disabled command (`disabled = true`) was dropped
			// from the maps above, so neither `known` nor the alias map
			// contains it. A network entry naming it is redundant, not a
			// mistake — exempt (canonical or alias) instead of erroring.
			if config.Commands.Disabled[cmd] {
				continue
			}
			if canonical, isAlias := aliasToCanonical[cmd]; isAlias {
				return fmt.Errorf("networks.%s disabled_commands: %q is an alias of %q, use the canonical name %q instead", netName, cmd, canonical, canonical)
			}
			if !known[cmd] {
				return fmt.Errorf("networks.%s disabled_commands: %q is not a known command", netName, cmd)
			}
		}
	}
	return nil
}
func (n *Network) getNextServer() (Server, error) {
	if len(n.Servers) == 0 {
		return Server{}, fmt.Errorf("network %q has no servers configured", n.Name)
	}
	s := n.Servers[n.nextServer]
	n.nextServer++
	if n.nextServer > len(n.Servers)-1 {
		n.nextServer = 0
	}
	return s, nil
}

func (s *Server) GetPort() int {
	if s.Port != 0 {
		return s.Port
	}
	if s.Ssl {
		return 6697
	} else {
		return 6667
	}
}

// defaultHiddenTools is the root hidden_tools default: the tool names whose calls skip IRC
// call notices unless the admin lists hidden_tools explicitly. A config that lists
// hidden_tools explicitly replaces the whole list, so a tool added here later (the
// clock tool was, in Dec 2026) is VISIBLE under such a config until it is added there.
func defaultHiddenTools() []string {
	return []string{"register_background_job", "check_ban_history", "query_channel_logs", "search_channel_logs", currentTimeToolName, "respond"}
}

func loadConfigDirOrDie(dir string) Config {
	config, err := loadConfigDir(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return config
}

func loadConfigDir(dir string) (Config, error) {
	var config Config

	mainFile := filepath.Join(dir, "config.toml")
	if _, err := toml.DecodeFile(mainFile, &config); err != nil {
		return config, fmt.Errorf("loading %s: %w", mainFile, err)
	}

	if config.MaxQueueDepth <= 0 {
		config.MaxQueueDepth = 5
	}
	if config.MaxImagePixels <= 0 {
		config.MaxImagePixels = defaultMaxImagePixels
	}
	// editimagesize is the independent cap for images resolved for EDITING
	// (usr_/web_ refs expanded into input_images): unset means edit variants
	// are minted at the same cap as the LLM view size (pre-knob behavior).
	if config.EditImageSize != "" {
		parts := strings.Split(config.EditImageSize, "x")
		if len(parts) != 2 {
			return config, fmt.Errorf("editimagesize must be in format WxH (e.g., 2048x2048)")
		}
		var w, h int
		if _, err := fmt.Sscanf(parts[0], "%d", &w); err != nil {
			return config, fmt.Errorf("invalid editimagesize width: %w", err)
		}
		if _, err := fmt.Sscanf(parts[1], "%d", &h); err != nil {
			return config, fmt.Errorf("invalid editimagesize height: %w", err)
		}
		if w <= 0 || h <= 0 {
			return config, fmt.Errorf("editimagesize dimensions must be positive (got %dx%d)", w, h)
		}
		config.EditImageWidth = w
		config.EditImageHeight = h
	}
	if config.ImagesDir == "" {
		config.ImagesDir = "data/images"
	}
	if len(config.HiddenTools) == 0 {
		config.HiddenTools = defaultHiddenTools()
	}
	if config.Bans.MaxDuration == "" {
		config.Bans.MaxDuration = "6h"
	}
	if config.Bans.DefaultDuration == "" {
		config.Bans.DefaultDuration = "5m"
	}
	config.Compaction.ApplyDefaults()
	if config.MentionSpam.Threshold == 0 {
		config.MentionSpam.Threshold = 2
	}
	config.Logging.SetDefaults()
	// [logging]'s two log-tool context knobs are the ROOT of their cascade
	// (command > service > here > built-in), so they are validated here.
	if err := validateLogToolsContextKnobs(config.Logging.LogToolsMaxContext, config.Logging.LogToolsDefaultContext, "[logging]:"); err != nil {
		return config, err
	}
	if config.TUI.ScrollbackLines == 0 {
		config.TUI.ScrollbackLines = 5000
	}
	if config.TUI.Scrollbar.Color == "" {
		config.TUI.Scrollbar.Color = "gray"
	}
	if config.TUI.Scrollbar.BackgroundColor == "" {
		config.TUI.Scrollbar.BackgroundColor = "black"
	}
	if config.TUI.Scrollbar.TrackColor == "" {
		config.TUI.Scrollbar.TrackColor = "darkgray"
	}
	if config.TUI.Scrollbar.Width == 0 {
		config.TUI.Scrollbar.Width = 1
	}
	for _, h := range config.TrustedImageHosts {
		if strings.ContainsAny(h, "*?") {
			return config, fmt.Errorf("trusted_image_hosts: wildcards are not supported (got %q) — list exact hostnames; a wildcarded SSRF-guard bypass is a footgun", h)
		}
		if strings.TrimSpace(h) == "" {
			return config, fmt.Errorf("trusted_image_hosts: empty hostname entry")
		}
	}
	for name, network := range config.Networks {
		network.Name = name
		if network.User == "" {
			network.User = network.Nick
		}
		if network.RealName == "" {
			network.RealName = network.Nick
		}
		if network.ReconnectDelay == nil {
			defaultDelay := 60 * time.Second
			network.ReconnectDelay = &defaultDelay
		}
		if network.Trigger == "" {
			network.Trigger = config.Trigger
		}
		if network.Quitmsg == "" {
			network.Quitmsg = config.Quitmsg
		}
		for _, cmd := range network.ConnectCommands {
			if strings.TrimSpace(cmd) == "" {
				return config, fmt.Errorf("networks.%s: connect_commands entries must be non-empty IRC lines", name)
			}
		}
		if network.IsBouncer() && network.IsEnabled() {
			if err := validateBouncerNetwork(name, network, config.Soju); err != nil {
				return config, err
			}
		}
		config.Networks[name] = network
	}

	if err := loadServicesFile(dir, &config); err != nil {
		return config, err
	}

	if err := loadMCPsFile(dir, &config); err != nil {
		return config, err
	}

	if err := loadCommandsInto(dir, &config); err != nil {
		return config, err
	}

	if err := loadTemplateVarsFile(dir, &config); err != nil {
		return config, err
	}

	if err := loadNoticesFile(dir, &config); err != nil {
		return config, err
	}

	config.Database.SetDefaults()

	if config.SessionsDisplayLimit == 0 {
		config.SessionsDisplayLimit = 10
	}

	if err := validateNetworkDisabledCommands(&config); err != nil {
		return config, err
	}

	return config, nil
}

// validateBouncerNetwork enforces the soju preconditions for one enabled
// bouncer network. Disabled networks are inert (validated at startup when
// they are actually dialed).
func validateBouncerNetwork(name string, network Network, soju *SojuConfig) error {
	if soju == nil {
		return fmt.Errorf("networks.%s: bouncer = true requires a [soju] section", name)
	}
	if strings.TrimSpace(soju.Host) == "" {
		return fmt.Errorf("[soju]: host is required when a network uses bouncer = true")
	}
	if soju.User == "" || soju.Pass == "" {
		return fmt.Errorf("[soju]: user and pass are required when a network uses bouncer = true")
	}
	if len(network.Servers) == 0 {
		return fmt.Errorf("networks.%s: bouncer = true requires at least one [[networks.<name>.servers]] entry — the first server entry is recorded as the upstream address for the bouncer network", name)
	}
	// The network name rides inside the downstream SASL username
	// ("<user>/<name>@bot") and as the soju network name in BouncerServ
	// commands; '/' and '@' are username-delimiters and would corrupt both.
	if strings.ContainsAny(name, "/@") {
		return fmt.Errorf("networks.%s: network names used with bouncer = true must not contain '/' or '@'", name)
	}
	return nil
}

func loadServicesFile(dir string, config *Config) error {
	if err := loadCommandFile(filepath.Join(dir, "services.toml"), &config.Services); err != nil {
		return fmt.Errorf("loading services: %w", err)
	}
	if config.Services == nil {
		config.Services = make(map[string]Service)
	}
	for name, service := range config.Services {
		if err := validateInjectionRole(service.InjectionRole, fmt.Sprintf("services.%s", name)); err != nil {
			return err
		}
		if err := validateAsyncResultDelivery(service.AsyncResultDelivery, fmt.Sprintf("services.%s", name)); err != nil {
			return err
		}
		if err := validateReasoningReplay(service.ReasoningReplay, fmt.Sprintf("services.%s", name)); err != nil {
			return err
		}
		if err := validateReasoningReplayFormat(service.ReasoningReplayFormat, fmt.Sprintf("services.%s", name)); err != nil {
			return err
		}
		if err := validateLogToolsKnobs(service.LogToolsMaxTokens, service.LogToolsMaxResults, service.LogToolsMaxContext, service.LogToolsDefaultContext, service.LogToolsWindow, fmt.Sprintf("services.%s", name)); err != nil {
			return err
		}
		if service.Parallel <= 0 {
			service.Parallel = 1
		}
		if service.ModelsMax < -1 {
			return fmt.Errorf("services.%s: models_max must be -1 (off), 0 (auto-detect via /props), or a positive model capacity", name)
		}
		if service.DisabledBuiltinTools == nil {
			service.DisabledBuiltinTools = config.DisabledBuiltinTools
		}
		if service.HiddenMCPTools == nil {
			service.HiddenMCPTools = config.HiddenMCPTools
		}
		if service.HiddenMCPToolSets == nil {
			service.HiddenMCPToolSets = config.HiddenMCPToolSets
		}
		config.Services[name] = service
	}
	return nil
}

type HiddenMCPToolSetConfig struct {
	Tools []string `toml:"tools"`
}

func loadMCPsFile(dir string, config *Config) error {
	path := filepath.Join(dir, "mcps.toml")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		config.MCPs = make(map[string]MCPConfig)
		config.MCPToolSets = make(map[string][]string)
		return nil
	}

	var raw map[string]toml.Primitive
	if _, err := toml.DecodeFile(path, &raw); err != nil {
		return fmt.Errorf("loading mcps: %w", err)
	}

	config.MCPToolSets = make(map[string][]string)
	if tsRaw, ok := raw["hidden_mcp_tool_sets"]; ok {
		var toolSets map[string]HiddenMCPToolSetConfig
		if err := toml.PrimitiveDecode(tsRaw, &toolSets); err != nil {
			return fmt.Errorf("loading mcps hidden_mcp_tool_sets: %w", err)
		}
		for name, ts := range toolSets {
			config.MCPToolSets[name] = ts.Tools
		}
		delete(raw, "hidden_mcp_tool_sets")
	}

	config.MCPs = make(map[string]MCPConfig)
	for name, prim := range raw {
		var mcpCfg MCPConfig
		if err := toml.PrimitiveDecode(prim, &mcpCfg); err != nil {
			return fmt.Errorf("loading mcps.%s: %w", name, err)
		}
		config.MCPs[name] = mcpCfg
	}

	for name, mcpCfg := range config.MCPs {
		if mcpCfg.Transport == "" {
			return fmt.Errorf("mcps.%s transport is required (stdio, http, or sse)", name)
		}
		if mcpCfg.Transport != "stdio" && mcpCfg.Transport != "http" && mcpCfg.Transport != "sse" {
			return fmt.Errorf("mcps.%s transport must be 'stdio', 'http', or 'sse'", name)
		}
		if mcpCfg.Transport == "stdio" && mcpCfg.Command == "" {
			return fmt.Errorf("mcps.%s command is required for stdio transport", name)
		}
		if (mcpCfg.Transport == "http" || mcpCfg.Transport == "sse") && mcpCfg.URL == "" {
			return fmt.Errorf("mcps.%s url is required for %s transport", name, mcpCfg.Transport)
		}
		if mcpCfg.Timeout == 0 {
			mcpCfg.Timeout = 30 * time.Second
		}
		if mcpCfg.KeepAlive == 0 && (mcpCfg.Transport == "http" || mcpCfg.Transport == "sse") {
			mcpCfg.KeepAlive = 30 * time.Second
		}
		config.MCPs[name] = mcpCfg
	}
	return nil
}

func loadTemplateVarsFile(dir string, config *Config) error {
	path := filepath.Join(dir, "templatevars.toml")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if config.TemplateVars == nil {
			config.TemplateVars = make(map[string]string)
		}
		return nil
	}
	if _, err := toml.DecodeFile(path, &config.TemplateVars); err != nil {
		return fmt.Errorf("loading templatevars: %w", err)
	}
	if config.TemplateVars == nil {
		config.TemplateVars = make(map[string]string)
	}
	return nil
}

// loadReloadableDir reloads MCPs, services, prompt enhancements, notices, and command definitions.
// Networks (including disabled_commands) are NOT reloaded — they are startup-only from config.toml.
func loadReloadableDir(dir string, config *Config) error {
	var tmpConfig Config

	tmpConfig.DisabledBuiltinTools = slices.Clone(config.DisabledBuiltinTools)
	tmpConfig.HiddenMCPTools = slices.Clone(config.HiddenMCPTools)
	tmpConfig.HiddenMCPToolSets = slices.Clone(config.HiddenMCPToolSets)
	// [logging] is not reloadable (it lives in config.toml), but command
	// validation reads it: the logtools/[logging]-disabled WARN in
	// validateAIConfig must judge a /reload against the boot-time value, not
	// the zero value of this temp Config — without this line, every logtools
	// command gets a "logging is disabled" WARN on each /reload while
	// logging is on. Read-only for the reload; nothing copies it back below.
	tmpConfig.Logging = config.Logging

	if err := loadMCPsFile(dir, &tmpConfig); err != nil {
		return err
	}

	if err := loadServicesFile(dir, &tmpConfig); err != nil {
		return err
	}

	if err := loadTemplateVarsFile(dir, &tmpConfig); err != nil {
		return err
	}

	commands, err := loadCommandsDir(dir, &tmpConfig)
	if err != nil {
		return err
	}
	tmpConfig.Commands = commands

	tmpConfig.Networks = config.Networks
	if err := validateNetworkDisabledCommands(&tmpConfig); err != nil {
		return err
	}

	if err := loadNoticesFile(dir, &tmpConfig); err != nil {
		return err
	}

	config.MCPs = tmpConfig.MCPs
	config.MCPToolSets = tmpConfig.MCPToolSets
	config.Services = tmpConfig.Services
	config.Commands = commands
	config.TemplateVars = tmpConfig.TemplateVars
	config.Notices = tmpConfig.Notices

	return nil
}

func loadCommandsInto(dir string, config *Config) error {
	commands, err := loadCommandsDir(dir, config)
	if err != nil {
		return err
	}
	config.Commands = commands
	return nil
}

func loadCommandsDir(dir string, config *Config) (Commands, error) {
	var commands Commands
	commands.Completions = make(map[string]AIConfig)
	commands.Chats = make(map[string]AIConfig)
	commands.Tools = make(map[string]MCPCommandConfig)

	presets, err := loadPresetsFile(dir)
	if err != nil {
		return commands, err
	}

	if err := loadCommandFileWithPresets(filepath.Join(dir, "completions.toml"), presets, &commands.Completions); err != nil {
		return commands, fmt.Errorf("loading completions: %w", err)
	}
	if err := loadCommandFileWithPresets(filepath.Join(dir, "chats.toml"), presets, &commands.Chats); err != nil {
		return commands, fmt.Errorf("loading chats: %w", err)
	}
	if err := loadCommandFile(filepath.Join(dir, "tools.toml"), &commands.Tools); err != nil {
		return commands, fmt.Errorf("loading tools: %w", err)
	}
	commands.Generators = make(map[string]GeneratorConfig)
	if err := loadCommandFileWithPresets(filepath.Join(dir, "generators.toml"), presets, &commands.Generators); err != nil {
		return commands, fmt.Errorf("loading generators: %w", err)
	}
	// Always non-nil so consumers can consult it without a guard (entries
	// are recorded by dropDisabled during validation below).
	commands.Disabled = make(map[string]bool)

	if err := validateCommands(&commands, config); err != nil {
		return commands, err
	}

	return commands, nil
}

func loadCommandFile(path string, dest any) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	_, err := toml.DecodeFile(path, dest)
	return err
}

// dropDisabled removes a `disabled = true` command from its section map
// BEFORE any validation runs (a mothballed command may reference a
// removed service or carry a broken template without blocking startup —
// keeping the config block around while inert is the point of the
// switch), and records the canonical name and aliases in
// Commands.Disabled so validateNetworkDisabledCommands can exempt them.
func dropDisabled[T any](commands *Commands, m map[string]T, section, name string, aliases []string) {
	loggerCfg.Info("command disabled, skipping", "section", section, "name", name, "aliases", aliases)
	delete(m, name)
	if commands.Disabled == nil {
		commands.Disabled = make(map[string]bool)
	}
	commands.Disabled[name] = true
	for _, alias := range aliases {
		commands.Disabled[alias] = true
	}
}

func validateCommands(commands *Commands, config *Config) error {
	for name, cfg := range commands.Completions {
		if cfg.Disabled {
			dropDisabled(commands, commands.Completions, "completions", name, cfg.Aliases)
			continue
		}
		cfg, err := validateAIConfig(cfg, name, "completions", config)
		if err != nil {
			return err
		}
		if err := validateMCPRefsFor("completions", name, cfg.MCPs, config); err != nil {
			return err
		}
		if err := validateAndSetAPIUserTemplate(&cfg, name, "completions"); err != nil {
			return err
		}
		commands.Completions[name] = cfg
	}

	for name, cfg := range commands.Chats {
		if cfg.Disabled {
			dropDisabled(commands, commands.Chats, "chats", name, cfg.Aliases)
			continue
		}
		cfg, err := validateAIConfig(cfg, name, "chats", config)
		if err != nil {
			return err
		}
		if cfg.ImageFormat != "" && cfg.ImageFormat != "webp" && cfg.ImageFormat != "jpg" && cfg.ImageFormat != "jpeg" {
			return fmt.Errorf("commands.chats.%s imageformat must be 'webp', 'jpg', or 'jpeg'", name)
		}
		if cfg.ImageQuality < 1 || cfg.ImageQuality > 100 {
			return fmt.Errorf("commands.chats.%s imagequality must be between 1 and 100", name)
		}
		if cfg.MaxImageSize != "" {
			parts := strings.Split(cfg.MaxImageSize, "x")
			if len(parts) != 2 {
				return fmt.Errorf("commands.chats.%s maximagesize must be in format WxH (e.g., 1024x1024)", name)
			}
			var w, h int
			if _, err := fmt.Sscanf(parts[0], "%d", &w); err != nil {
				return fmt.Errorf("commands.chats.%s invalid maximagesize width: %w", name, err)
			}
			if _, err := fmt.Sscanf(parts[1], "%d", &h); err != nil {
				return fmt.Errorf("commands.chats.%s invalid maximagesize height: %w", name, err)
			}
			cfg.MaxImageWidth = w
			cfg.MaxImageHeight = h
		}
		if cfg.System != "" {
			tmpl, err := template.New(name + "_system").Parse(cfg.System)
			if err != nil {
				return fmt.Errorf("commands.chats.%s system prompt template parse error: %w", name, err)
			}
			cfg.SystemTmpl = tmpl
			if err := validateTemplate(cfg.SystemTmpl); err != nil {
				return fmt.Errorf("commands.chats.%s system prompt template validation error: %w", name, err)
			}
		}
		if err := validateMCPRefsFor("chats", name, cfg.MCPs, config); err != nil {
			return err
		}
		if err := validateAndSetAPIUserTemplate(&cfg, name, "chats"); err != nil {
			return err
		}
		commands.Chats[name] = cfg
	}

	for name, cfg := range commands.Tools {
		cfg.Name = name
		if cfg.MCP == "" {
			return fmt.Errorf("commands.tools.%s mcp is required", name)
		}
		if mcpCfg, ok := config.MCPs[cfg.MCP]; ok {
			if cfg.Timeout == 0 {
				cfg.Timeout = mcpCfg.Timeout
			}
		} else {
			return fmt.Errorf("commands.tools.%s mcp %s is undefined", name, cfg.MCP)
		}
		if cfg.Tool == "" {
			return fmt.Errorf("commands.tools.%s tool is required", name)
		}
		if cfg.OutputTemplate != "" {
			tmpl, err := template.New(name + "_output").Funcs(toolTemplateFuncMap).Parse(cfg.OutputTemplate)
			if err != nil {
				return fmt.Errorf("commands.tools.%s template parse error: %w", name, err)
			}
			dummyData := map[string]any{
				"example":  "test",
				"items":    []any{map[string]any{"field": "val"}},
				"_nick":    "test",
				"_channel": "#test",
				"_network": "test",
			}
			var buf strings.Builder
			if err := tmpl.Execute(&buf, dummyData); err != nil {
				return fmt.Errorf("commands.tools.%s template validation error: %w", name, err)
			}
			cfg.outputTmpl = tmpl
		}
		commands.Tools[name] = cfg
	}

	for name, cfg := range commands.Generators {
		if cfg.AIConfig.Disabled {
			dropDisabled(commands, commands.Generators, "generators", name, cfg.Aliases)
			continue
		}
		ai, err := validateAIConfig(cfg.AIConfig, name, "generators", config)
		if err != nil {
			return err
		}
		cfg.AIConfig = ai
		if cfg.System != "" {
			tmpl, err := template.New(name + "_system").Parse(cfg.System)
			if err != nil {
				return fmt.Errorf("commands.generators.%s system prompt template parse error: %w", name, err)
			}
			cfg.SystemTmpl = tmpl
			if err := validateTemplate(cfg.SystemTmpl); err != nil {
				return fmt.Errorf("commands.generators.%s system prompt template validation error: %w", name, err)
			}
		}
		if err := validateMCPRefsFor("generators", name, cfg.MCPs, config); err != nil {
			return err
		}
		if err := validateAndSetAPIUserTemplate(&cfg.AIConfig, name, "generators"); err != nil {
			return err
		}
		if cfg.Log != nil {
			if err := validateLogQuerySpec(cfg.Log, name); err != nil {
				return err
			}
		}
		// prompt is optional (absent = args required at dispatch), but a
		// non-empty whitespace-only one is a typo that would silently
		// grant optional-args dispatch and send a blank user message —
		// reject it loudly with the admin's section name.
		if cfg.Prompt != "" && strings.TrimSpace(cfg.Prompt) == "" {
			return fmt.Errorf("commands.generators.%s prompt is blank (whitespace only): remove it or set a real instruction", name)
		}
		commands.Generators[name] = cfg
	}

	return nil
}

// validateLogQuerySpec applies defaults then rejects values that can only be
// mistakes. An empty window (unset) takes the default (documented); anything
// that does not parse with parseWindowDuration's grammar (s/m/h/d, compound,
// d suffix — e.g. "-5h", "12x", "0h") is an error.
func validateLogQuerySpec(spec *LogQuerySpec, name string) error {
	applyLogQueryDefaults(spec)
	// from/to are query_channel_logs TOOL ARGUMENTS (range mode), never
	// config fields — a static range in [name.log] would be a mistake
	// (config windows are relative). Loud rejection beats silent ignore.
	if spec.From != "" || spec.To != "" {
		return fmt.Errorf("commands.generators.%s log from/to are tool arguments (range mode), not config fields — config windows are relative (use window)", name)
	}
	if _, err := spec.windowDuration(); err != nil {
		return fmt.Errorf("commands.generators.%s log %w", name, err)
	}
	if spec.MaxTokens < 0 {
		return fmt.Errorf("commands.generators.%s log max_tokens must be positive (got %d)", name, spec.MaxTokens)
	}
	for _, ev := range spec.Events {
		if !knownLogEvents[ev] {
			return fmt.Errorf("commands.generators.%s log events: %q is not a loggable IRC command", name, ev)
		}
	}
	return nil
}

// validateInjectionRole rejects unknown guidance Knob 1 values at load
// time so a typo cannot silently fall back to "system" (guidanceRole's
// fallback exists only for hand-built configs that skip validation).
func validateInjectionRole(role, where string) error {
	switch role {
	case "", RoleSystem, RoleDeveloper, RoleUser:
		return nil
	}
	return fmt.Errorf("%s injection_role must be one of \"system\", \"developer\", \"user\" (got %q)", where, role)
}

// validateAsyncResultDelivery rejects unknown async delivery modes at load
// time (asyncResultDelivery's fallback exists only for hand-built configs).
func validateAsyncResultDelivery(mode, where string) error {
	switch mode {
	case "", asyncDeliveryMessage, asyncDeliveryTool:
		return nil
	}
	return fmt.Errorf("%s async_result_delivery must be one of \"message\", \"tool\" (got %q)", where, mode)
}

// validateReasoningReplay rejects unknown reasoning-replay modes at load
// time (reasoningReplay's fallback exists only for hand-built configs that
// skip ApplyDefaults — e.g. unit-test construction).
func validateReasoningReplay(mode, where string) error {
	switch mode {
	case "", ReasoningReplayOff, ReasoningReplayToolCalls, ReasoningReplayAlways:
		return nil
	}
	return fmt.Errorf("%s reasoningreplay must be one of \"off\", \"tool_calls\", \"always\" (got %q)", where, mode)
}

// validateReasoningReplayFormat rejects unknown replay wire forms at load
// time (reasoningReplayFormat's fallback exists only for hand-built configs
// that skip ApplyDefaults).
func validateReasoningReplayFormat(format, where string) error {
	switch format {
	case "", ReasoningReplayFormatText, ReasoningReplayFormatDetails:
		return nil
	}
	return fmt.Errorf("%s reasoningreplayformat must be one of \"text\", \"details\" (got %q)", where, format)
}

func validateAndSetAPIUserTemplate(cfg *AIConfig, name, section string) error {
	if cfg.APIUser == "" {
		return nil
	}
	tmpl, err := template.New(name + "_api_user").Parse(cfg.APIUser)
	if err != nil {
		return fmt.Errorf("commands.%s.%s api_user template parse error: %w", section, name, err)
	}
	if err := validateTemplate(tmpl); err != nil {
		return fmt.Errorf("commands.%s.%s api_user template validation error: %w", section, name, err)
	}
	cfg.apiUserTmpl = tmpl
	return nil
}

func validateAIConfig(cfg AIConfig, name, section string, config *Config) (AIConfig, error) {
	cfg.Name = name
	for _, alias := range cfg.Aliases {
		if alias == name {
			return cfg, fmt.Errorf("commands.%s.%s aliases: %q is the same as the canonical name", section, name, alias)
		}
		if strings.TrimSpace(alias) == "" {
			return cfg, fmt.Errorf("commands.%s.%s aliases: alias must not be empty or whitespace", section, name)
		}
		for _, builtin := range builtinCommandNames {
			if alias == builtin {
				return cfg, fmt.Errorf("commands.%s.%s aliases: %q conflicts with builtin command %q", section, name, alias, builtin)
			}
		}
	}
	if service, ok := config.Services[cfg.Service]; ok {
		if err := validateInjectionRole(cfg.InjectionRole, fmt.Sprintf("commands.%s.%s", section, name)); err != nil {
			return cfg, err
		}
		if err := validateAsyncResultDelivery(cfg.AsyncResultDelivery, fmt.Sprintf("commands.%s.%s", section, name)); err != nil {
			return cfg, err
		}
		if err := validateReasoningReplay(cfg.ReasoningReplay, fmt.Sprintf("commands.%s.%s", section, name)); err != nil {
			return cfg, err
		}
		if err := validateReasoningReplayFormat(cfg.ReasoningReplayFormat, fmt.Sprintf("commands.%s.%s", section, name)); err != nil {
			return cfg, err
		}
		if err := validateLogToolsKnobs(cfg.LogToolsMaxTokens, cfg.LogToolsMaxResults, cfg.LogToolsMaxContext, cfg.LogToolsDefaultContext, cfg.LogToolsWindow, fmt.Sprintf("commands.%s.%s", section, name)); err != nil {
			return cfg, err
		}
		cfg.ApplyDefaults(service)
		// After ApplyDefaults on purpose: the opt-in may be inherited from
		// the service, and only the materialized value says whether this
		// command's turns would offer the tools. config.Logging is read from
		// the Config under construction — loadReloadableDir seeds the
		// reload's temp Config with the boot-time [logging] for exactly this
		// check ([logging] is not reloadable, and reloadAll holds configMu
		// for writing while it reloads, so the live global cannot be read
		// here).
		if logToolsLoggingMismatch(cfg, config.Logging.Enabled) {
			loggerCfg.Warn("logtools is set but [logging] is disabled — the log tools will not be offered", "command", fmt.Sprintf("commands.%s.%s", section, name))
		}
	} else {
		return cfg, fmt.Errorf("commands.%s.%s service %s is undefined", section, name, cfg.Service)
	}
	return cfg, nil
}

func validateMCPRefsFor(section, name string, mcpRefs []string, config *Config) error {
	for _, mcpName := range mcpRefs {
		if _, ok := config.MCPs[mcpName]; !ok {
			return fmt.Errorf("commands.%s.%s mcps references undefined MCP: %s", section, name, mcpName)
		}
	}
	return nil
}
