package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"text/template"
	"time"

	markdowntoirc "github.com/knivey/dave/MarkdownToIRC"
	"github.com/lrstanley/girc"
	logxi "github.com/mgutz/logxi/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createTestConfigDir(t *testing.T, mainTOML string, extraFiles map[string]string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dave_test_config_*")
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(mainTOML), 0644))

	for name, content := range extraFiles {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0644))
	}

	return dir
}

func TestAIConfigApplyDefaults(t *testing.T) {
	tests := []struct {
		name   string
		cfg    AIConfig
		svc    Service
		expect func(AIConfig) AIConfig
	}{
		{
			name: "all zeros applies all defaults",
			cfg:  AIConfig{},
			svc: Service{
				MaxTokens:           100,
				MaxCompletionTokens: 200,
				Temperature:         0.7,
			},
			expect: func(cfg AIConfig) AIConfig {
				cfg.MaxTokens = 100
				cfg.MaxCompletionTokens = 200
				cfg.Temperature = 0.7
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "preserves existing values",
			cfg: AIConfig{
				MaxTokens:   500,
				Temperature: 1.5,
				MaxImages:   3,
			},
			svc: Service{
				MaxTokens:   100,
				Temperature: 0.7,
			},
			expect: func(cfg AIConfig) AIConfig {
				cfg.MaxTokens = 500
				cfg.Temperature = 1.5
				cfg.MaxImages = 3
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "maxTokens zero uses MaxCompletionTokens from service",
			cfg: AIConfig{
				MaxTokens: 0,
			},
			svc: Service{
				MaxTokens:           0,
				MaxCompletionTokens: 300,
			},
			expect: func(cfg AIConfig) AIConfig {
				cfg.MaxTokens = 0
				cfg.MaxCompletionTokens = 300
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "maxTokens set but maxCompletionTokens zero uses service default",
			cfg: AIConfig{
				MaxTokens: 500,
			},
			svc: Service{
				MaxTokens:           100,
				MaxCompletionTokens: 300,
			},
			expect: func(cfg AIConfig) AIConfig {
				cfg.MaxTokens = 500
				cfg.MaxCompletionTokens = 300
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "maxImages defaults to 5 when zero",
			cfg:  AIConfig{},
			svc:  Service{},
			expect: func(cfg AIConfig) AIConfig {
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "maxImages preserves non-zero value",
			cfg: AIConfig{
				MaxImages: 10,
			},
			svc: Service{},
			expect: func(cfg AIConfig) AIConfig {
				cfg.MaxImages = 10
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "maxContextImages defaults to 5 when zero",
			cfg: AIConfig{
				MaxImages: 3,
			},
			svc: Service{},
			expect: func(cfg AIConfig) AIConfig {
				cfg.MaxImages = 3
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "api_user inherits from service when empty",
			cfg:  AIConfig{},
			svc:  Service{APIUser: "dave/{{.Network}}/{{.Nick}}"},
			expect: func(cfg AIConfig) AIConfig {
				cfg.APIUser = "dave/{{.Network}}/{{.Nick}}"
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "api_user preserves command-level value",
			cfg:  AIConfig{APIUser: "irc:{{.Nick}}"},
			svc:  Service{APIUser: "dave/{{.Network}}/{{.Nick}}"},
			expect: func(cfg AIConfig) AIConfig {
				cfg.APIUser = "irc:{{.Nick}}"
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "retry_on_empty preserves explicit value",
			cfg:  AIConfig{RetryOnEmpty: intPtr(3)},
			svc:  Service{},
			expect: func(cfg AIConfig) AIConfig {
				cfg.RetryOnEmpty = intPtr(3)
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				return cfg
			},
		},
		{
			name: "retry_on_empty zero disables retry",
			cfg:  AIConfig{RetryOnEmpty: intPtr(0)},
			svc:  Service{},
			expect: func(cfg AIConfig) AIConfig {
				cfg.RetryOnEmpty = intPtr(0)
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				return cfg
			},
		},
		{
			name: "disabled_builtin_tools nil inherits from service",
			cfg:  AIConfig{},
			svc:  Service{DisabledBuiltinTools: []string{"ban_user"}},
			expect: func(cfg AIConfig) AIConfig {
				cfg.DisabledBuiltinTools = []string{"ban_user"}
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "disabled_builtin_tools set overrides service",
			cfg:  AIConfig{DisabledBuiltinTools: []string{"check_ban_history"}},
			svc:  Service{DisabledBuiltinTools: []string{"ban_user"}},
			expect: func(cfg AIConfig) AIConfig {
				cfg.DisabledBuiltinTools = []string{"check_ban_history"}
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "disabled_builtin_tools empty slice overrides service to none disabled",
			cfg:  AIConfig{DisabledBuiltinTools: []string{}},
			svc:  Service{DisabledBuiltinTools: []string{"ban_user"}},
			expect: func(cfg AIConfig) AIConfig {
				cfg.DisabledBuiltinTools = []string{}
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "disabled_builtin_tools both nil means nil no disable",
			cfg:  AIConfig{},
			svc:  Service{},
			expect: func(cfg AIConfig) AIConfig {
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "load_notice defaults on for llama services",
			cfg:  AIConfig{},
			svc:  Service{Type: "llama"},
			expect: func(cfg AIConfig) AIConfig {
				cfg.LoadNotice = boolPtr(true)
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "load_notice service false overrides llama type default",
			cfg:  AIConfig{},
			svc:  Service{Type: "llama", LoadNotice: boolPtr(false)},
			expect: func(cfg AIConfig) AIConfig {
				cfg.LoadNotice = boolPtr(false)
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "load_notice defaults off for non-llama services",
			cfg:  AIConfig{},
			svc:  Service{Type: "openai"},
			expect: func(cfg AIConfig) AIConfig {
				cfg.LoadNotice = boolPtr(false)
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "load_notice service true opts in for non-llama services",
			cfg:  AIConfig{},
			svc:  Service{LoadNotice: boolPtr(true)},
			expect: func(cfg AIConfig) AIConfig {
				cfg.LoadNotice = boolPtr(true)
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "load_notice command value beats service",
			cfg:  AIConfig{LoadNotice: boolPtr(false)},
			svc:  Service{Type: "llama", LoadNotice: boolPtr(true)},
			expect: func(cfg AIConfig) AIConfig {
				cfg.LoadNotice = boolPtr(false)
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.ApplyDefaults(tt.svc)
			want := tt.expect(AIConfig{})
			assert.Equal(t, want.MaxTokens, cfg.MaxTokens, "MaxTokens")
			assert.Equal(t, want.MaxCompletionTokens, cfg.MaxCompletionTokens, "MaxCompletionTokens")
			assert.Equal(t, want.Temperature, cfg.Temperature, "Temperature")
			assert.Equal(t, want.MaxImages, cfg.MaxImages, "MaxImages")
			assert.Equal(t, want.MaxContextImages, cfg.MaxContextImages, "MaxContextImages")
			assert.Equal(t, want.ImageFormat, cfg.ImageFormat, "ImageFormat")
			assert.Equal(t, want.ImageQuality, cfg.ImageQuality, "ImageQuality")
			assert.Equal(t, want.MaxImageSize, cfg.MaxImageSize, "MaxImageSize")
			assert.Equal(t, want.APIUser, cfg.APIUser, "APIUser")
			assert.Equal(t, want.RetryOnEmpty, cfg.RetryOnEmpty, "RetryOnEmpty")
			assert.Equal(t, want.DisabledBuiltinTools, cfg.DisabledBuiltinTools, "DisabledBuiltinTools")
			// ApplyDefaults always resolves LoadNotice to non-nil (nil ->
			// type default); compare as booleans so cases written before the
			// field (expecting nil) stay valid as "false".
			wantLoadNotice := want.LoadNotice != nil && *want.LoadNotice
			gotLoadNotice := cfg.LoadNotice != nil && *cfg.LoadNotice
			assert.Equal(t, wantLoadNotice, gotLoadNotice, "LoadNotice")
		})
	}
}

// TestAIConfigApplyDefaults_GuidanceKnobs pins the guidance knob cascades
// (see docs/superpowers/specs/2026-10-08-guidance-injection-role-design.md):
// Knob 1 (injection_role) materializes command > service > "system";
// Knob 2 (needsusersuffix) cascades command > service but deliberately
// stays nil when unset — its default is model-dependent (anthropic/
// auto-detection) and resolved at call time by needsUserSuffix.
func TestAIConfigApplyDefaults_GuidanceKnobs(t *testing.T) {
	tests := []struct {
		name           string
		cfg            AIConfig
		svc            Service
		wantRole       string
		wantNeedsUsers *bool
	}{
		{
			name:           "unset everywhere defaults to system, nil suffix",
			cfg:            AIConfig{},
			svc:            Service{},
			wantRole:       RoleSystem,
			wantNeedsUsers: nil,
		},
		{
			name:           "service values inherited",
			cfg:            AIConfig{},
			svc:            Service{InjectionRole: RoleDeveloper, NeedsUserSuffix: boolPtr(true)},
			wantRole:       RoleDeveloper,
			wantNeedsUsers: boolPtr(true),
		},
		{
			name:           "command beats service",
			cfg:            AIConfig{InjectionRole: RoleUser, NeedsUserSuffix: boolPtr(false)},
			svc:            Service{InjectionRole: RoleDeveloper, NeedsUserSuffix: boolPtr(true)},
			wantRole:       RoleUser,
			wantNeedsUsers: boolPtr(false),
		},
		{
			name:           "command role set, suffix inherits service",
			cfg:            AIConfig{InjectionRole: RoleDeveloper},
			svc:            Service{NeedsUserSuffix: boolPtr(true)},
			wantRole:       RoleDeveloper,
			wantNeedsUsers: boolPtr(true),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.ApplyDefaults(tt.svc)
			assert.Equal(t, tt.wantRole, cfg.InjectionRole, "InjectionRole")
			assert.Equal(t, tt.wantNeedsUsers, cfg.NeedsUserSuffix, "NeedsUserSuffix")
			assert.Equal(t, tt.wantRole, guidanceRole(cfg), "guidanceRole resolves the materialized value")
		})
	}
}

// TestLoadConfigDirRejectsInvalidInjectionRole pins load-time validation:
// an unknown Knob 1 value fails the chats load instead of silently
// falling back to system.
func TestLoadConfigDirRejectsInvalidInjectionRole(t *testing.T) {
	dir := createTestConfigDir(t, `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`, map[string]string{
		"services.toml": `
[localsvc]
type = "llama"
`,
		"chats.toml": `
[badrole]
service = "localsvc"
model = "m"
injection_role = "root"
`,
	})
	defer os.RemoveAll(dir)

	_, err := loadConfigDir(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "injection_role")
	assert.Contains(t, err.Error(), "root")
}

// TestLoadConfigDirRejectsInvalidInjectionRoleService pins the service-level
// validation branch: a bad Knob 1 value in services.toml fails load even
// when every command is unset.
func TestLoadConfigDirRejectsInvalidInjectionRoleService(t *testing.T) {
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": `
[localsvc]
type = "llama"
injection_role = "assistant"
`,
	})
	defer os.RemoveAll(dir)

	_, err := loadConfigDir(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "injection_role")
	assert.Contains(t, err.Error(), "localsvc")
}

// TestAIConfigApplyDefaults_ReasoningReplay pins the reasoning-replay-mode
// cascade: command > service > "tool_calls" (the value production Verified
// against gemma4/llama.cpp/OpenRouter contracts — see reasoningreplay.go).
// Setting "off" at any level opts that level out of the default.
func TestAIConfigApplyDefaults_ReasoningReplay(t *testing.T) {
	tests := []struct {
		name string
		cfg  AIConfig
		svc  Service
		want string
	}{
		{
			name: "unset everywhere defaults to tool_calls",
			cfg:  AIConfig{},
			svc:  Service{},
			want: ReasoningReplayToolCalls,
		},
		{
			name: "service value inherited",
			cfg:  AIConfig{},
			svc:  Service{ReasoningReplay: ReasoningReplayOff},
			want: ReasoningReplayOff,
		},
		{
			name: "command beats service",
			cfg:  AIConfig{ReasoningReplay: ReasoningReplayAlways},
			svc:  Service{ReasoningReplay: ReasoningReplayOff},
			want: ReasoningReplayAlways,
		},
		{
			name: "command off opt-out beats tool_calls service",
			cfg:  AIConfig{ReasoningReplay: ReasoningReplayOff},
			svc:  Service{ReasoningReplay: ReasoningReplayToolCalls},
			want: ReasoningReplayOff,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.ApplyDefaults(tt.svc)
			assert.Equal(t, tt.want, cfg.ReasoningReplay, "ReasoningReplay")
			assert.Equal(t, tt.want, reasoningReplay(cfg), "reasoningReplay resolves the materialized value")
		})
	}
}

// TestLoadConfigDirRejectsInvalidReasoningReplay pins load-time validation
// of reasoningreplay on chat commands: an unknown mode fails the chats load
// instead of silently falling back to the default.
func TestLoadConfigDirRejectsInvalidReasoningReplay(t *testing.T) {
	dir := createTestConfigDir(t, `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`, map[string]string{
		"services.toml": `
[localsvc]
type = "llama"
`,
		"chats.toml": `
[badmode]
service = "localsvc"
model = "m"
reasoningreplay = "sometimes"
`,
	})
	defer os.RemoveAll(dir)

	_, err := loadConfigDir(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reasoningreplay")
	assert.Contains(t, err.Error(), "sometimes")
}

// TestLoadConfigDirReasoningReplayServiceValues pins the service-level
// validation branch: every valid mode passes load in services.toml, and a
// bad one fails even when every command is unset.
func TestLoadConfigDirReasoningReplayServiceValues(t *testing.T) {
	for _, mode := range []string{ReasoningReplayOff, ReasoningReplayToolCalls, ReasoningReplayAlways} {
		t.Run("valid "+mode, func(t *testing.T) {
			dir := createTestConfigDir(t, "", map[string]string{
				"services.toml": `
[localsvc]
type = "llama"
reasoningreplay = "` + mode + `"
`,
			})
			defer os.RemoveAll(dir)
			_, err := loadConfigDir(dir)
			require.NoError(t, err)
		})
	}

	t.Run("invalid mode rejected", func(t *testing.T) {
		dir := createTestConfigDir(t, "", map[string]string{
			"services.toml": `
[localsvc]
type = "llama"
reasoningreplay = "bogus"
`,
		})
		defer os.RemoveAll(dir)
		_, err := loadConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reasoningreplay")
		assert.Contains(t, err.Error(), "localsvc")
	})
}

// TestAIConfigApplyDefaults_ReasoningReplayFormat pins the format knob's
// cascade (command > service > "text") and the defensive resolver: valid
// values pass through, garbage falls back to "text" so a hand-built
// AIConfig can never leak an unknown wire form into the serializers.
func TestAIConfigApplyDefaults_ReasoningReplayFormat(t *testing.T) {
	tests := []struct {
		name string
		cfg  AIConfig
		svc  Service
		want string
	}{
		{
			name: "unset everywhere defaults to text",
			cfg:  AIConfig{},
			svc:  Service{},
			want: ReasoningReplayFormatText,
		},
		{
			name: "service value inherited",
			cfg:  AIConfig{},
			svc:  Service{ReasoningReplayFormat: ReasoningReplayFormatDetails},
			want: ReasoningReplayFormatDetails,
		},
		{
			name: "command beats service",
			cfg:  AIConfig{ReasoningReplayFormat: ReasoningReplayFormatText},
			svc:  Service{ReasoningReplayFormat: ReasoningReplayFormatDetails},
			want: ReasoningReplayFormatText,
		},
		{
			name: "command details beats text service",
			cfg:  AIConfig{ReasoningReplayFormat: ReasoningReplayFormatDetails},
			svc:  Service{ReasoningReplayFormat: ReasoningReplayFormatText},
			want: ReasoningReplayFormatDetails,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.ApplyDefaults(tt.svc)
			assert.Equal(t, tt.want, cfg.ReasoningReplayFormat, "ReasoningReplayFormat")
			assert.Equal(t, tt.want, reasoningReplayFormat(cfg), "resolver matches the materialized value")
		})
	}

	t.Run("resolver maps garbage to text", func(t *testing.T) {
		assert.Equal(t, ReasoningReplayFormatText, reasoningReplayFormat(AIConfig{ReasoningReplayFormat: "bogus"}))
	})
}

// TestLoadConfigDirRejectsInvalidReasoningReplayFormat pins load-time
// validation of reasoningreplayformat on chat commands: an unknown format
// fails the chats load instead of silently falling back to text.
func TestLoadConfigDirRejectsInvalidReasoningReplayFormat(t *testing.T) {
	dir := createTestConfigDir(t, `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`, map[string]string{
		"services.toml": `
[localsvc]
type = "llama"
`,
		"chats.toml": `
[badformat]
service = "localsvc"
model = "m"
reasoningreplayformat = "array"
`,
	})
	defer os.RemoveAll(dir)

	_, err := loadConfigDir(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reasoningreplayformat")
	assert.Contains(t, err.Error(), "array")
}

// TestLoadConfigDirReasoningReplayFormatServiceValues pins the service-level
// branch: both formats load, and a bad one names the service.
func TestLoadConfigDirReasoningReplayFormatServiceValues(t *testing.T) {
	for _, format := range []string{ReasoningReplayFormatText, ReasoningReplayFormatDetails} {
		t.Run("valid "+format, func(t *testing.T) {
			dir := createTestConfigDir(t, "", map[string]string{
				"services.toml": `
[localsvc]
type = "llama"
reasoningreplayformat = "` + format + `"
`,
			})
			defer os.RemoveAll(dir)
			_, err := loadConfigDir(dir)
			require.NoError(t, err)
		})
	}

	t.Run("invalid format rejected", func(t *testing.T) {
		dir := createTestConfigDir(t, "", map[string]string{
			"services.toml": `
[localsvc]
type = "llama"
reasoningreplayformat = "nope"
`,
		})
		defer os.RemoveAll(dir)
		_, err := loadConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reasoningreplayformat")
		assert.Contains(t, err.Error(), "localsvc")
	})
}

// TestLoadConfigDirNeedsUserSuffixExplicitFalse pins the Knob 2 tri-state
// through TOML: an explicit false decodes to a non-nil *bool (suppressing
// even anthropic auto-detect) and stays distinguishable from unset.
func TestLoadConfigDirNeedsUserSuffixExplicitFalse(t *testing.T) {
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": `
[svc]
baseurl = "http://localhost"
`,
		"chats.toml": `
[off]
service = "svc"
model = "anthropic/claude-sonnet-4.6"
needsusersuffix = false

[on]
service = "svc"
model = "anthropic/claude-sonnet-4.6"
needsusersuffix = true

[auto]
service = "svc"
model = "anthropic/claude-sonnet-4.6"
`,
	})
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)

	off := cfg.Commands.Chats["off"]
	require.NotNil(t, off.NeedsUserSuffix, "explicit false must decode non-nil")
	assert.False(t, *off.NeedsUserSuffix)
	assert.False(t, needsUserSuffix(off), "explicit false suppresses anthropic auto-detect")

	on := cfg.Commands.Chats["on"]
	require.NotNil(t, on.NeedsUserSuffix)
	assert.True(t, *on.NeedsUserSuffix)

	auto := cfg.Commands.Chats["auto"]
	assert.Nil(t, auto.NeedsUserSuffix, "unset must stay nil (auto)")
	assert.True(t, needsUserSuffix(auto), "auto resolves anthropic")
}

// TestAIConfigApplyDefaults_AsyncResultDelivery pins the delivery-mode
// cascade: command > service > "message".
func TestAIConfigApplyDefaults_AsyncResultDelivery(t *testing.T) {
	tests := []struct {
		name string
		cfg  AIConfig
		svc  Service
		want string
	}{
		{"unset everywhere defaults to message", AIConfig{}, Service{}, asyncDeliveryMessage},
		{"service value inherited", AIConfig{}, Service{AsyncResultDelivery: asyncDeliveryTool}, asyncDeliveryTool},
		{"command beats service", AIConfig{AsyncResultDelivery: asyncDeliveryMessage}, Service{AsyncResultDelivery: asyncDeliveryTool}, asyncDeliveryMessage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.ApplyDefaults(tt.svc)
			assert.Equal(t, tt.want, cfg.AsyncResultDelivery, "AsyncResultDelivery")
		})
	}
}

// TestLoadConfigDirRejectsInvalidAsyncResultDelivery pins load-time
// validation of the delivery mode.
func TestLoadConfigDirRejectsInvalidAsyncResultDelivery(t *testing.T) {
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": `
[svc]
baseurl = "http://localhost"
`,
		"chats.toml": `
[badmode]
service = "svc"
model = "m"
async_result_delivery = "owl"
`,
	})
	defer os.RemoveAll(dir)

	_, err := loadConfigDir(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "async_result_delivery")
	assert.Contains(t, err.Error(), "owl")
}

// TestLoadConfigDirAsyncResultRoleTemplate pins the load path for
// role-aware system templates: a chats.toml system prompt branching on
// {{.AsyncResultRole}} parses and validates (the dummy render in
// validateTemplate must provide the field).
func TestLoadConfigDirAsyncResultRoleTemplate(t *testing.T) {
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": `
[svc]
baseurl = "http://localhost"
`,
		"chats.toml": `
[rolechat]
service = "svc"
model = "m"
system = 'Background results arrive in {{if eq .AsyncResultRole "user"}}a user message{{else}}a system message{{end}}.'
`,
	})
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	chat := cfg.Commands.Chats["rolechat"]
	require.NotNil(t, chat.SystemTmpl)

	var buf bytes.Buffer
	require.NoError(t, chat.SystemTmpl.Execute(&buf, SystemPromptData{AsyncResultRole: RoleUser}))
	assert.Equal(t, "Background results arrive in a user message.", buf.String())
}

func TestServerGetPort(t *testing.T) {
	tests := []struct {
		name string
		s    Server
		want int
	}{
		{
			name: "port set returns port",
			s:    Server{Port: 8080},
			want: 8080,
		},
		{
			name: "SSL defaults to 6697",
			s:    Server{Ssl: true},
			want: 6697,
		},
		{
			name: "non-SSL defaults to 6667",
			s:    Server{},
			want: 6667,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.s.GetPort(), "GetPort()")
		})
	}
}

func TestNetworkGetNextServer(t *testing.T) {
	t.Run("cycles through servers", func(t *testing.T) {
		n := Network{
			Servers:    []Server{{Host: "a"}, {Host: "b"}, {Host: "c"}},
			nextServer: 0,
		}

		want := []string{"a", "b", "c", "a", "b"}
		for _, w := range want {
			got, err := n.getNextServer()
			require.NoError(t, err, "unexpected error")
			assert.Equal(t, w, got.Host, "getNextServer()")
		}
	})

	t.Run("handles single server", func(t *testing.T) {
		n := Network{
			Servers:    []Server{{Host: "single"}},
			nextServer: 0,
		}

		for i := 0; i < 5; i++ {
			got, err := n.getNextServer()
			require.NoError(t, err, "unexpected error")
			assert.Equal(t, "single", got.Host, "getNextServer()")
		}
	})

	t.Run("returns error for empty servers", func(t *testing.T) {
		n := Network{Name: "testnet"}
		_, err := n.getNextServer()
		require.Error(t, err, "expected error for empty servers")
		assert.Contains(t, err.Error(), "no servers", "error message")
	})
}

func TestChatCommandNameSetting(t *testing.T) {
	mainTOML := ``
	servicesTOML := `
[test]
maxtokens = 100
maxhistory = 10
`
	chatsTOML := `
[chat1]
service = "test"

[chat2]
service = "test"
aliases = ["custom"]

[chat3]
service = "test"
system = "Hello {{.Nick}}"

[chat4]
service = "test"
system = "Static message"
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"services.toml": servicesTOML,
		"chats.toml":    chatsTOML,
	})
	defer os.RemoveAll(dir)

	config := loadConfigDirOrDie(dir)

	tests := []struct {
		name        string
		wantName    string
		wantAliases []string
		hasTmpl     bool
	}{
		{"chat1", "chat1", nil, false},
		{"chat2", "chat2", []string{"custom"}, false},
		{"chat3", "chat3", nil, true},
		{"chat4", "chat4", nil, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, ok := config.Commands.Chats[tt.name]
			require.True(t, ok, "command %s not found", tt.name)
			assert.Equal(t, tt.wantName, cfg.Name, "Name")
			assert.Equal(t, tt.wantAliases, cfg.Aliases, "Aliases")
			assert.Equal(t, tt.hasTmpl, cfg.SystemTmpl != nil, "SystemTmpl presence")
		})
	}
}

func TestChatCommandAliases(t *testing.T) {
	mainTOML := ``
	servicesTOML := `
[test]
maxtokens = 100
maxhistory = 10
`
	chatsTOML := `
[chat1]
service = "test"
aliases = ["gpt", "ask"]

[chat2]
service = "test"
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"services.toml": servicesTOML,
		"chats.toml":    chatsTOML,
	})
	defer os.RemoveAll(dir)

	config := loadConfigDirOrDie(dir)

	chat1 := config.Commands.Chats["chat1"]
	assert.Equal(t, "chat1", chat1.Name)
	assert.Equal(t, []string{"gpt", "ask"}, chat1.Aliases)

	chat2 := config.Commands.Chats["chat2"]
	assert.Equal(t, "chat2", chat2.Name)
	assert.Nil(t, chat2.Aliases)
}

func TestValidateAIConfigAliasValidation(t *testing.T) {
	cfg := Config{Services: map[string]Service{"svc": {}}}

	t.Run("alias equals canonical name rejected", func(t *testing.T) {
		_, err := validateAIConfig(AIConfig{Service: "svc", Aliases: []string{"mychat"}}, "mychat", "chats", &cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "same as the canonical name")
	})

	t.Run("empty alias rejected", func(t *testing.T) {
		_, err := validateAIConfig(AIConfig{Service: "svc", Aliases: []string{""}}, "mychat", "chats", &cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must not be empty")
	})

	t.Run("whitespace-only alias rejected", func(t *testing.T) {
		_, err := validateAIConfig(AIConfig{Service: "svc", Aliases: []string{"  "}}, "mychat", "chats", &cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must not be empty")
	})

	t.Run("alias collides with builtin rejected", func(t *testing.T) {
		_, err := validateAIConfig(AIConfig{Service: "svc", Aliases: []string{"stop"}}, "mychat", "chats", &cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflicts with builtin")
		assert.Contains(t, err.Error(), "stop")
	})

	t.Run("valid aliases pass", func(t *testing.T) {
		_, err := validateAIConfig(AIConfig{Service: "svc", Aliases: []string{"gpt", "ask"}}, "chat", "chats", &cfg)
		require.NoError(t, err)
	})
}

func TestSystemPromptTemplateValidation(t *testing.T) {
	tests := []struct {
		name        string
		templateStr string
		wantErr     bool
	}{
		{
			name:        "valid template with all variables",
			templateStr: "Hello {{.Nick}} from {{.BotNick}} in {{.Channel}} on {{.Network}}",
			wantErr:     false,
		},
		{
			name:        "valid template with some variables",
			templateStr: "Welcome {{.Nick}}!",
			wantErr:     false,
		},
		{
			name:        "valid template no variables",
			templateStr: "Static system prompt",
			wantErr:     false,
		},
		{
			name:        "invalid template undefined variable",
			templateStr: "Hello {{.Undefined}}",
			wantErr:     true,
		},
		{
			name:        "invalid template extra variables",
			templateStr: "Hello {{.Nick}} {{.Extra}}",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl, err := template.New("test").Parse(tt.templateStr)
			require.NoError(t, err, "failed to parse template")
			err = validateTemplate(tmpl)
			assert.Equal(t, tt.wantErr, err != nil, "validateTemplate() error")
		})
	}
}

func TestImageConfigValidation(t *testing.T) {
	tests := []struct {
		name      string
		mainTOML  string
		chatsTOML string
		wantW     int
		wantH     int
		wantFmt   string
		wantQ     int
	}{
		{
			name:     "defaults applied",
			mainTOML: ``,
			chatsTOML: `[chat1]
service = "test"`,
			wantW:   1024,
			wantH:   1024,
			wantFmt: "jpg",
			wantQ:   75,
		},
		{
			name:     "valid jpg format",
			mainTOML: ``,
			chatsTOML: `[chat1]
service = "test"
imageformat = "jpg"`,
			wantFmt: "jpg",
		},
		{
			name:     "valid webp format",
			mainTOML: ``,
			chatsTOML: `[chat1]
service = "test"
imageformat = "webp"`,
			wantFmt: "webp",
		},
		{
			name:     "valid jpeg format",
			mainTOML: ``,
			chatsTOML: `[chat1]
service = "test"
imageformat = "jpeg"`,
			wantFmt: "jpeg",
		},
		{
			name:     "valid quality 50",
			mainTOML: ``,
			chatsTOML: `[chat1]
service = "test"
imagequality = 50`,
			wantQ: 50,
		},
		{
			name:     "valid maximagesize 1024x1024",
			mainTOML: ``,
			chatsTOML: `[chat1]
service = "test"
maximagesize = "1024x1024"`,
			wantW: 1024,
			wantH: 1024,
		},
		{
			name:     "valid maximagesize 1024x768",
			mainTOML: ``,
			chatsTOML: `[chat1]
service = "test"
maximagesize = "1024x768"`,
			wantW: 1024,
			wantH: 768,
		},
		{
			name:     "valid maximagesize 1920x1080",
			mainTOML: ``,
			chatsTOML: `[chat1]
service = "test"
maximagesize = "1920x1080"`,
			wantW: 1920,
			wantH: 1080,
		},
	}

	var servicesTOML = `
[test]
maxtokens = 100
`
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := createTestConfigDir(t, tt.mainTOML, map[string]string{
				"services.toml": servicesTOML,
				"chats.toml":    tt.chatsTOML,
			})
			defer os.RemoveAll(dir)

			config := loadConfigDirOrDie(dir)
			cfg := config.Commands.Chats["chat1"]

			if tt.wantW > 0 {
				assert.Equal(t, tt.wantW, cfg.MaxImageWidth, "MaxImageWidth")
			}
			if tt.wantH > 0 {
				assert.Equal(t, tt.wantH, cfg.MaxImageHeight, "MaxImageHeight")
			}
			if tt.wantFmt != "" {
				assert.Equal(t, tt.wantFmt, cfg.ImageFormat, "ImageFormat")
			}
			if tt.wantQ > 0 {
				assert.Equal(t, tt.wantQ, cfg.ImageQuality, "ImageQuality")
			}
		})
	}
}

func TestNetworkIsEnabled(t *testing.T) {
	tests := []struct {
		name    string
		enabled *bool
		expect  bool
	}{
		{"nil defaults to true", nil, true},
		{"explicit true", boolPtr(true), true},
		{"explicit false", boolPtr(false), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := Network{Enabled: tt.enabled}
			assert.Equal(t, tt.expect, n.IsEnabled(), "IsEnabled()")
		})
	}
}

func TestLoadConfigDirNetworkEnabledDefault(t *testing.T) {
	t.Run("network without enabled field defaults to true", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		config := loadConfigDirOrDie(dir)
		net, ok := config.Networks["testnet"]
		require.True(t, ok, "network testnet not found")
		assert.True(t, net.IsEnabled(), "network should be enabled by default when enabled field is omitted")
	})

	t.Run("network with enabled false", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
enabled = false
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		config := loadConfigDirOrDie(dir)
		net := config.Networks["testnet"]
		assert.False(t, net.IsEnabled(), "network should be disabled when explicitly set to false")
	})
}

func boolPtr(b bool) *bool {
	return &b
}

func TestLoadConfigDirNetworkIdentityDefaults(t *testing.T) {
	t.Run("user and real_name default to nick", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "mybot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		config := loadConfigDirOrDie(dir)
		net := config.Networks["testnet"]
		assert.Equal(t, "mybot", net.User, "User should default to Nick")
		assert.Equal(t, "mybot", net.RealName, "RealName should default to Nick")
	})

	t.Run("user and real_name can be set independently", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "mybot"
user = "botuser"
real_name = "The Bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		config := loadConfigDirOrDie(dir)
		net := config.Networks["testnet"]
		assert.Equal(t, "mybot", net.Nick)
		assert.Equal(t, "botuser", net.User)
		assert.Equal(t, "The Bot", net.RealName)
	})
}

func TestLoadConfigDirNetworkReconnectDelay(t *testing.T) {
	t.Run("reconnect_delay defaults to 60s", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		config := loadConfigDirOrDie(dir)
		net := config.Networks["testnet"]
		assert.Equal(t, 60*time.Second, *net.ReconnectDelay)
	})

	t.Run("reconnect_delay can be configured", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
reconnect_delay = "30s"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		config := loadConfigDirOrDie(dir)
		net := config.Networks["testnet"]
		assert.Equal(t, 30*time.Second, *net.ReconnectDelay)
	})

	t.Run("reconnect_delay can be set to 0s", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
reconnect_delay = "0s"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		config := loadConfigDirOrDie(dir)
		net := config.Networks["testnet"]
		require.NotNil(t, net.ReconnectDelay)
		assert.Equal(t, time.Duration(0), *net.ReconnectDelay)
	})
}

func TestLoadConfigDirNetworkSASL(t *testing.T) {
	t.Run("no sasl config by default", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		config := loadConfigDirOrDie(dir)
		net := config.Networks["testnet"]
		assert.Nil(t, net.SASL)
	})

	t.Run("sasl config loads correctly", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"

[networks.testnet.sasl]
user = "mybot"
pass = "secret123"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		config := loadConfigDirOrDie(dir)
		net := config.Networks["testnet"]
		require.NotNil(t, net.SASL)
		assert.Equal(t, "mybot", net.SASL.User)
		assert.Equal(t, "secret123", net.SASL.Pass)
	})
}

func intPtr(i int) *int {
	return &i
}

func TestGetPastebinPreviewLines(t *testing.T) {
	tests := []struct {
		name     string
		chCfg    ChannelConfig
		pastebin PastebinConfig
		want     int
	}{
		{
			name:     "defaults to 3 when nothing set",
			chCfg:    ChannelConfig{},
			pastebin: PastebinConfig{},
			want:     3,
		},
		{
			name:     "channel overrides pastebin config",
			chCfg:    ChannelConfig{PastebinPreviewLines: intPtr(1)},
			pastebin: PastebinConfig{PastebinPreviewLines: intPtr(5)},
			want:     1,
		},
		{
			name:     "falls back to pastebin config when channel not set",
			chCfg:    ChannelConfig{},
			pastebin: PastebinConfig{PastebinPreviewLines: intPtr(3)},
			want:     3,
		},
		{
			name:     "falls back to pastebin config clamped by default maxLines",
			chCfg:    ChannelConfig{},
			pastebin: PastebinConfig{PastebinPreviewLines: intPtr(7)},
			want:     4,
		},
		{
			name:     "pastebin config with explicit maxLines not clamped",
			chCfg:    ChannelConfig{MaxLines: 10},
			pastebin: PastebinConfig{PastebinPreviewLines: intPtr(7)},
			want:     7,
		},
		{
			name:     "zero disables preview",
			chCfg:    ChannelConfig{PastebinPreviewLines: intPtr(0)},
			pastebin: PastebinConfig{},
			want:     0,
		},
		{
			name:     "negative value clamped to 0",
			chCfg:    ChannelConfig{PastebinPreviewLines: intPtr(-5)},
			pastebin: PastebinConfig{},
			want:     0,
		},
		{
			name:     "value equal to maxLines clamped to maxLines-1",
			chCfg:    ChannelConfig{MaxLines: 5, PastebinPreviewLines: intPtr(5)},
			pastebin: PastebinConfig{},
			want:     4,
		},
		{
			name:     "value greater than maxLines clamped to maxLines-1",
			chCfg:    ChannelConfig{MaxLines: 3, PastebinPreviewLines: intPtr(10)},
			pastebin: PastebinConfig{},
			want:     2,
		},
		{
			name:     "maxLines defaults to 5 when clamping",
			chCfg:    ChannelConfig{PastebinPreviewLines: intPtr(5)},
			pastebin: PastebinConfig{},
			want:     4,
		},
		{
			name:     "pastebin config value also clamped by maxLines",
			chCfg:    ChannelConfig{MaxLines: 2},
			pastebin: PastebinConfig{PastebinPreviewLines: intPtr(10)},
			want:     1,
		},
		{
			name:     "channel zero disables even when pastebin config set",
			chCfg:    ChannelConfig{PastebinPreviewLines: intPtr(0)},
			pastebin: PastebinConfig{PastebinPreviewLines: intPtr(5)},
			want:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.chCfg.GetPastebinPreviewLines(tt.pastebin)
			assert.Equal(t, tt.want, got, "GetPastebinPreviewLines()")
		})
	}
}

func TestParallelToolCallsCascading(t *testing.T) {
	tests := []struct {
		name   string
		cfg    AIConfig
		svc    Service
		expect bool
	}{
		{
			name:   "not set in either defaults to true",
			cfg:    AIConfig{},
			svc:    Service{},
			expect: true,
		},
		{
			name: "set only in service cascades to command",
			cfg:  AIConfig{},
			svc: Service{
				ParallelToolCalls: boolPtr(false),
			},
			expect: false,
		},
		{
			name: "set only in command uses command value",
			cfg: AIConfig{
				ParallelToolCalls: boolPtr(false),
			},
			svc:    Service{},
			expect: false,
		},
		{
			name: "set in both command overrides service",
			cfg: AIConfig{
				ParallelToolCalls: boolPtr(true),
			},
			svc: Service{
				ParallelToolCalls: boolPtr(false),
			},
			expect: true,
		},
		{
			name: "explicit true in service cascades to command",
			cfg:  AIConfig{},
			svc: Service{
				ParallelToolCalls: boolPtr(true),
			},
			expect: true,
		},
		{
			name: "explicit false in command overrides service true",
			cfg: AIConfig{
				ParallelToolCalls: boolPtr(false),
			},
			svc: Service{
				ParallelToolCalls: boolPtr(true),
			},
			expect: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.ApplyDefaults(tt.svc)
			got := true
			if cfg.ParallelToolCalls != nil {
				got = *cfg.ParallelToolCalls
			}
			assert.Equal(t, tt.expect, got, "ParallelToolCalls")
		})
	}
}

func TestLoadCommandsDirAPIUser(t *testing.T) {
	t.Run("valid api_user template parses correctly", func(t *testing.T) {
		mainTOML := `
trigger = "."
`
		chatsTOML := `
[-test]
service = "svc"
model = "m"
api_user = "dave/{{.Network}}/{{.Nick}}"
`
		servicesTOML := `
[svc]
baseurl = "http://localhost"
`
		dir := createTestConfigDir(t, mainTOML, map[string]string{
			"chats.toml":    chatsTOML,
			"services.toml": servicesTOML,
		})
		defer os.RemoveAll(dir)

		config := loadConfigDirOrDie(dir)
		cfg, ok := config.Commands.Chats["-test"]
		require.True(t, ok)
		assert.Equal(t, "dave/{{.Network}}/{{.Nick}}", cfg.APIUser)
		assert.NotNil(t, cfg.apiUserTmpl)
	})

	t.Run("invalid api_user template fails to load", func(t *testing.T) {
		mainTOML := `
trigger = "."
`
		chatsTOML := `
[-test]
service = "svc"
model = "m"
api_user = "{{.BadField"
`
		servicesTOML := `
[svc]
baseurl = "http://localhost"
`
		dir := createTestConfigDir(t, mainTOML, map[string]string{
			"chats.toml":    chatsTOML,
			"services.toml": servicesTOML,
		})
		defer os.RemoveAll(dir)

		_, err := loadConfigDir(dir)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "api_user template parse error")
	})

	t.Run("empty api_user does not create template", func(t *testing.T) {
		mainTOML := `
trigger = "."
`
		chatsTOML := `
[-test]
service = "svc"
model = "m"
`
		servicesTOML := `
[svc]
baseurl = "http://localhost"
`
		dir := createTestConfigDir(t, mainTOML, map[string]string{
			"chats.toml":    chatsTOML,
			"services.toml": servicesTOML,
		})
		defer os.RemoveAll(dir)

		config := loadConfigDirOrDie(dir)
		cfg, ok := config.Commands.Chats["-test"]
		require.True(t, ok)
		assert.Equal(t, "", cfg.APIUser)
		assert.Nil(t, cfg.apiUserTmpl)
	})

	t.Run("api_user inherits from service", func(t *testing.T) {
		mainTOML := `
trigger = "."
`
		chatsTOML := `
[-test]
service = "svc"
model = "m"
`
		servicesTOML := `
[svc]
baseurl = "http://localhost"
api_user = "svc/{{.Nick}}"
`
		dir := createTestConfigDir(t, mainTOML, map[string]string{
			"chats.toml":    chatsTOML,
			"services.toml": servicesTOML,
		})
		defer os.RemoveAll(dir)

		config := loadConfigDirOrDie(dir)
		cfg, ok := config.Commands.Chats["-test"]
		require.True(t, ok)
		assert.Equal(t, "svc/{{.Nick}}", cfg.APIUser)
		assert.NotNil(t, cfg.apiUserTmpl)
	})
}

func TestLoadConfigDirMaxImagePixels(t *testing.T) {
	t.Run("maximagepixels defaults to 50MP", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		cfg := loadConfigDirOrDie(dir)
		assert.Equal(t, 50_000_000, cfg.MaxImagePixels)
	})

	t.Run("maximagepixels explicit value overrides default", func(t *testing.T) {
		mainTOML := `
maximagepixels = 100000000
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		cfg := loadConfigDirOrDie(dir)
		assert.Equal(t, 100_000_000, cfg.MaxImagePixels)
	})

	t.Run("maximagepixels zero or negative falls back to default", func(t *testing.T) {
		mainTOML := `
maximagepixels = -5
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		cfg := loadConfigDirOrDie(dir)
		assert.Equal(t, 50_000_000, cfg.MaxImagePixels)
	})
}

func TestLoadConfigDirTrustedImageHosts(t *testing.T) {
	dir := createTestConfigDir(t, `
trusted_image_hosts = ["img.example.com", "IMG.other.host"]
`, nil)
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{"img.example.com", "IMG.other.host"}, cfg.TrustedImageHosts,
		"hosts load verbatim (case preserved); matching is case-insensitive at use site")
}

func TestLoadConfigDirRejectsWildcardTrustedImageHost(t *testing.T) {
	for _, tc := range []struct {
		entry   string
		wantErr string
	}{
		{entry: "*.example.com", wantErr: "wildcard"},
		{entry: "img.*.com", wantErr: "wildcard"},
		{entry: "?", wantErr: "wildcard"},
		{entry: "", wantErr: "empty hostname"},
		{entry: "   ", wantErr: "empty hostname"},
	} {
		t.Run(fmt.Sprintf("entry %q", tc.entry), func(t *testing.T) {
			dir := createTestConfigDir(t, "trusted_image_hosts = [\""+tc.entry+"\"]\n", nil)
			defer os.RemoveAll(dir)

			_, err := loadConfigDir(dir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "trusted_image_hosts")
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestLoadConfigDirImagesDirDefault(t *testing.T) {
	dir := createTestConfigDir(t, "", nil)
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	assert.Equal(t, "data/images", cfg.ImagesDir)
}

func TestLoadConfigDirHiddenToolsDefault(t *testing.T) {
	t.Run("hidden_tools defaults to all builtin tools", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		cfg := loadConfigDirOrDie(dir)
		assert.Equal(t, []string{"register_background_job", "check_ban_history", "query_channel_logs", "search_channel_logs", currentTimeToolName, "respond"}, cfg.HiddenTools)
	})

	t.Run("hidden_tools explicit value overrides default", func(t *testing.T) {
		mainTOML := `
hidden_tools = ["ban_user"]
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		cfg := loadConfigDirOrDie(dir)
		assert.Equal(t, []string{"ban_user"}, cfg.HiddenTools)
	})

	t.Run("disabled_builtin_tools defaults to nil", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		cfg := loadConfigDirOrDie(dir)
		assert.Nil(t, cfg.DisabledBuiltinTools, "disabled_builtin_tools should default to nil")
	})

	t.Run("disabled_builtin_tools explicit value", func(t *testing.T) {
		mainTOML := `
disabled_builtin_tools = ["ban_user", "check_ban_history"]
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		cfg := loadConfigDirOrDie(dir)
		assert.Equal(t, []string{"ban_user", "check_ban_history"}, cfg.DisabledBuiltinTools)
	})
}

func TestHiddenMCPToolsCascade(t *testing.T) {
	tests := []struct {
		name   string
		cfg    AIConfig
		svc    Service
		expect func(AIConfig) AIConfig
	}{
		{
			name: "hidden_mcp_tools nil inherits from service",
			cfg:  AIConfig{},
			svc:  Service{HiddenMCPTools: []string{"wait_for_job"}},
			expect: func(cfg AIConfig) AIConfig {
				cfg.HiddenMCPTools = []string{"wait_for_job"}
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "hidden_mcp_tools set overrides service",
			cfg:  AIConfig{HiddenMCPTools: []string{"cancel_job"}},
			svc:  Service{HiddenMCPTools: []string{"wait_for_job"}},
			expect: func(cfg AIConfig) AIConfig {
				cfg.HiddenMCPTools = []string{"cancel_job"}
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "hidden_mcp_tools empty slice overrides service to none",
			cfg:  AIConfig{HiddenMCPTools: []string{}},
			svc:  Service{HiddenMCPTools: []string{"wait_for_job"}},
			expect: func(cfg AIConfig) AIConfig {
				cfg.HiddenMCPTools = []string{}
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "hidden_mcp_tool_sets nil inherits from service",
			cfg:  AIConfig{},
			svc:  Service{HiddenMCPToolSets: []string{"img-async-management"}},
			expect: func(cfg AIConfig) AIConfig {
				cfg.HiddenMCPToolSets = []string{"img-async-management"}
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "hidden_mcp_tool_sets set overrides service",
			cfg:  AIConfig{HiddenMCPToolSets: []string{"custom-set"}},
			svc:  Service{HiddenMCPToolSets: []string{"img-async-management"}},
			expect: func(cfg AIConfig) AIConfig {
				cfg.HiddenMCPToolSets = []string{"custom-set"}
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
		{
			name: "both nil means nil",
			cfg:  AIConfig{},
			svc:  Service{},
			expect: func(cfg AIConfig) AIConfig {
				cfg.MaxImages = 5
				cfg.MaxContextImages = 5
				cfg.ImageFormat = "jpg"
				cfg.ImageQuality = 75
				cfg.MaxImageSize = "1024x1024"
				cfg.RetryOnEmpty = intPtr(1)
				return cfg
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.ApplyDefaults(tt.svc)
			want := tt.expect(AIConfig{})
			assert.Equal(t, want.HiddenMCPTools, cfg.HiddenMCPTools, "HiddenMCPTools")
			assert.Equal(t, want.HiddenMCPToolSets, cfg.HiddenMCPToolSets, "HiddenMCPToolSets")
		})
	}
}

func TestResolveHiddenMCPToolsFrom(t *testing.T) {
	sets := map[string][]string{
		"img-async-management": {"wait_for_job", "cancel_job", "get_job_status", "list_jobs"},
		"debug-tools":          {"verbose_log", "dump_state"},
	}

	tests := []struct {
		name     string
		tools    []string
		setNames []string
		want     []string
	}{
		{
			name:     "nil inputs",
			tools:    nil,
			setNames: nil,
			want:     nil,
		},
		{
			name:     "empty inputs",
			tools:    []string{},
			setNames: []string{},
			want:     nil,
		},
		{
			name:     "tools only",
			tools:    []string{"wait_for_job", "cancel_job"},
			setNames: nil,
			want:     []string{"wait_for_job", "cancel_job"},
		},
		{
			name:     "set only",
			tools:    nil,
			setNames: []string{"img-async-management"},
			want:     []string{"wait_for_job", "cancel_job", "get_job_status", "list_jobs"},
		},
		{
			name:     "set and tools merged deduped",
			tools:    []string{"wait_for_job", "extra_tool"},
			setNames: []string{"img-async-management"},
			want:     []string{"wait_for_job", "cancel_job", "get_job_status", "list_jobs", "extra_tool"},
		},
		{
			name:     "multiple sets",
			tools:    nil,
			setNames: []string{"img-async-management", "debug-tools"},
			want:     []string{"wait_for_job", "cancel_job", "get_job_status", "list_jobs", "verbose_log", "dump_state"},
		},
		{
			name:     "unknown set ignored",
			tools:    []string{"my_tool"},
			setNames: []string{"nonexistent"},
			want:     []string{"my_tool"},
		},
		{
			name:     "dedup across set and tools",
			tools:    []string{"wait_for_job"},
			setNames: []string{"img-async-management"},
			want:     []string{"wait_for_job", "cancel_job", "get_job_status", "list_jobs"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveHiddenMCPToolsFrom(sets, tt.tools, tt.setNames)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsMCPToolHidden(t *testing.T) {
	hidden := []string{"wait_for_job", "cancel_job", "img-mcp-async.get_job_status", "other-server.specific_tool"}

	tests := []struct {
		name       string
		toolName   string
		serverName string
		hidden     []string
		want       bool
	}{
		{name: "bare match", toolName: "wait_for_job", serverName: "img-mcp-async", hidden: hidden, want: true},
		{name: "bare no match", toolName: "generate_image", serverName: "img-mcp", hidden: hidden, want: false},
		{name: "server prefixed match", toolName: "get_job_status", serverName: "img-mcp-async", hidden: hidden, want: true},
		{name: "server prefixed wrong server", toolName: "get_job_status", serverName: "img-mcp", hidden: hidden, want: false},
		{name: "server prefixed match other", toolName: "specific_tool", serverName: "other-server", hidden: hidden, want: true},
		{name: "empty hidden list", toolName: "wait_for_job", serverName: "img-mcp-async", hidden: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isMCPToolHidden(tt.toolName, tt.serverName, tt.hidden))
		})
	}
}

func TestLoadMCPsFileWithToolSets(t *testing.T) {
	mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	mcpsTOML := `
[img-mcp]
transport = "http"
url = "http://localhost:8080/sync"

[img-mcp-async]
transport = "http"
url = "http://localhost:8080/async"

[hidden_mcp_tool_sets.img-async-management]
tools = ["wait_for_job", "cancel_job", "get_job_status", "list_jobs"]
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"mcps.toml": mcpsTOML,
	})
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)
	assert.Contains(t, cfg.MCPs, "img-mcp")
	assert.Contains(t, cfg.MCPs, "img-mcp-async")
	assert.Equal(t, map[string][]string{
		"img-async-management": {"wait_for_job", "cancel_job", "get_job_status", "list_jobs"},
	}, cfg.MCPToolSets)
}

func TestLoadMCPsFileWithoutToolSets(t *testing.T) {
	mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	mcpsTOML := `
[img-mcp]
transport = "http"
url = "http://localhost:8080/sync"
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"mcps.toml": mcpsTOML,
	})
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)
	assert.Empty(t, cfg.MCPToolSets)
}

func TestLoadMCPsFileMissing(t *testing.T) {
	mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	dir := createTestConfigDir(t, mainTOML, nil)
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)
	assert.Empty(t, cfg.MCPToolSets)
	assert.Empty(t, cfg.MCPs)
}

func TestRootToServiceCascade(t *testing.T) {
	mainTOML := `
disabled_builtin_tools = ["ban_user"]
hidden_mcp_tools = ["wait_for_job"]
hidden_mcp_tool_sets = ["img-async-management"]
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	servicesTOML := `
[myservice]
baseurl = "http://localhost:8000/v1"
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"services.toml": servicesTOML,
	})
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)
	svc := cfg.Services["myservice"]
	assert.Equal(t, []string{"ban_user"}, svc.DisabledBuiltinTools, "service should inherit root disabled_builtin_tools")
	assert.Equal(t, []string{"wait_for_job"}, svc.HiddenMCPTools, "service should inherit root hidden_mcp_tools")
	assert.Equal(t, []string{"img-async-management"}, svc.HiddenMCPToolSets, "service should inherit root hidden_mcp_tool_sets")
}

// TestLoadConfigDirServiceContextWindow covers the per-service context
// window consumed by ShouldAutoCompact's service-first cascade: it must
// load from services.toml and default to 0 (fallback semantics) when unset.
func TestLoadConfigDirServiceContextWindow(t *testing.T) {
	mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	servicesTOML := `
[bigctx]
baseurl = "http://localhost:8000/v1"
context_window = 200000

[nodefault]
baseurl = "http://localhost:8001/v1"
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"services.toml": servicesTOML,
	})
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)
	assert.Equal(t, 200000, cfg.Services["bigctx"].ContextWindow,
		"service context_window must load from services.toml")
	assert.Equal(t, 0, cfg.Services["nodefault"].ContextWindow,
		"unset service context_window must default to 0 (fall back to [compaction])")
}

func TestLoadConfigDirEditImageSize(t *testing.T) {
	mainTOML := func(knob string) string {
		if knob != "" {
			knob += "\n"
		}
		return knob + `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	}

	t.Run("valid WxH parses into dims", func(t *testing.T) {
		dir := createTestConfigDir(t, mainTOML("editimagesize = \"2048x2048\"\n"), nil)
		cfg, err := loadConfigDir(dir)
		require.NoError(t, err)
		assert.Equal(t, 2048, cfg.EditImageWidth)
		assert.Equal(t, 2048, cfg.EditImageHeight)
	})

	t.Run("unset stays zero", func(t *testing.T) {
		dir := createTestConfigDir(t, mainTOML(""), nil)
		cfg, err := loadConfigDir(dir)
		require.NoError(t, err)
		assert.Equal(t, 0, cfg.EditImageWidth)
		assert.Equal(t, 0, cfg.EditImageHeight)
	})

	t.Run("missing x separator rejected", func(t *testing.T) {
		dir := createTestConfigDir(t, mainTOML("editimagesize = \"2048\"\n"), nil)
		_, err := loadConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "editimagesize")
	})

	t.Run("nonnumeric dims rejected", func(t *testing.T) {
		dir := createTestConfigDir(t, mainTOML("editimagesize = \"axb\"\n"), nil)
		_, err := loadConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "editimagesize")
	})

	t.Run("zero dim rejected", func(t *testing.T) {
		dir := createTestConfigDir(t, mainTOML("editimagesize = \"0x1024\"\n"), nil)
		_, err := loadConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "editimagesize")
	})
}

func TestLoadConfigDirLoadNotice(t *testing.T) {
	mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	servicesTOML := `
[router]
type = "llama"
baseurl = "http://localhost:8000/v1"

[router-off]
type = "llama"
baseurl = "http://localhost:8001/v1"
load_notice = false

[cloud]
baseurl = "https://api.example.com/v1/"
`
	chatsTOML := `
[inherit]
service = "router"
model = "m1"

[optout]
service = "router"
model = "m2"
load_notice = false

[optin]
service = "cloud"
model = "m3"
load_notice = true

[clouddefault]
service = "cloud"
model = "m4"

[disabled-service]
service = "router-off"
model = "m5"

[re-enable]
service = "router-off"
model = "m6"
load_notice = true
`
	completionsTOML := `
[comp]
service = "router"
model = "m7"
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"services.toml":    servicesTOML,
		"chats.toml":       chatsTOML,
		"completions.toml": completionsTOML,
	})
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)
	assert.Equal(t, boolPtr(true), cfg.Commands.Chats["inherit"].LoadNotice,
		"type = llama service enables the model-load notice by default")
	assert.Equal(t, boolPtr(false), cfg.Commands.Chats["optout"].LoadNotice,
		"chat-level load_notice = false opts out of the llama default")
	assert.Equal(t, boolPtr(true), cfg.Commands.Chats["optin"].LoadNotice,
		"chat-level load_notice = true opts in on a non-llama service")
	assert.Equal(t, boolPtr(false), cfg.Commands.Chats["clouddefault"].LoadNotice,
		"non-llama service without load_notice stays off")
	assert.Equal(t, boolPtr(false), cfg.Commands.Chats["disabled-service"].LoadNotice,
		"service-level load_notice = false overrides the llama type default")
	assert.Equal(t, boolPtr(true), cfg.Commands.Chats["re-enable"].LoadNotice,
		"chat-level load_notice = true beats a service-level false")
	assert.Equal(t, boolPtr(true), cfg.Commands.Completions["comp"].LoadNotice,
		"completions get the same cascade")
}

func TestRootToServiceCascadeServiceOverrides(t *testing.T) {
	mainTOML := `
disabled_builtin_tools = ["ban_user"]
hidden_mcp_tools = ["wait_for_job"]
hidden_mcp_tool_sets = ["img-async-management"]
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	servicesTOML := `
[myservice]
baseurl = "http://localhost:8000/v1"
disabled_builtin_tools = ["check_ban_history"]
hidden_mcp_tools = ["cancel_job"]
hidden_mcp_tool_sets = ["custom-set"]
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"services.toml": servicesTOML,
	})
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)
	svc := cfg.Services["myservice"]
	assert.Equal(t, []string{"check_ban_history"}, svc.DisabledBuiltinTools, "service should override root disabled_builtin_tools")
	assert.Equal(t, []string{"cancel_job"}, svc.HiddenMCPTools, "service should override root hidden_mcp_tools")
	assert.Equal(t, []string{"custom-set"}, svc.HiddenMCPToolSets, "service should override root hidden_mcp_tool_sets")
}

func TestRootToServiceCascadeServiceEmptyOverrides(t *testing.T) {
	mainTOML := `
disabled_builtin_tools = ["ban_user"]
hidden_mcp_tools = ["wait_for_job"]
hidden_mcp_tool_sets = ["img-async-management"]
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	servicesTOML := `
[myservice]
baseurl = "http://localhost:8000/v1"
disabled_builtin_tools = []
hidden_mcp_tools = []
hidden_mcp_tool_sets = []
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"services.toml": servicesTOML,
	})
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)
	svc := cfg.Services["myservice"]
	assert.Equal(t, []string{}, svc.DisabledBuiltinTools, "service empty slice should override root to none")
	assert.Equal(t, []string{}, svc.HiddenMCPTools, "service empty slice should override root to none")
	assert.Equal(t, []string{}, svc.HiddenMCPToolSets, "service empty slice should override root to none")
}

func TestFullCascadeRootToCommand(t *testing.T) {
	mainTOML := `
hidden_mcp_tools = ["wait_for_job", "cancel_job"]
hidden_mcp_tool_sets = ["img-async-management"]
disabled_builtin_tools = ["ban_user"]
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	servicesTOML := `
[myservice]
baseurl = "http://localhost:8000/v1"
`
	chatsTOML := `
[mychat]
service = "myservice"
system = "test"
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"services.toml": servicesTOML,
		"chats.toml":    chatsTOML,
	})
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)
	chat := cfg.Commands.Chats["mychat"]
	assert.Equal(t, []string{"ban_user"}, chat.DisabledBuiltinTools, "command should inherit root→service→command disabled_builtin_tools")
	assert.Equal(t, []string{"wait_for_job", "cancel_job"}, chat.HiddenMCPTools, "command should inherit root→service→command hidden_mcp_tools")
	assert.Equal(t, []string{"img-async-management"}, chat.HiddenMCPToolSets, "command should inherit root→service→command hidden_mcp_tool_sets")
}

func TestLoadChatsReasoningSummary(t *testing.T) {
	mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	servicesTOML := `
[myservice]
baseurl = "http://localhost:8000/v1"
`
	chatsTOML := `
[withsummary]
service = "myservice"
system = "test"
responses_api = true
reasoningeffort = "medium"
reasoningsummary = "auto"

[withoutsummary]
service = "myservice"
system = "test"
responses_api = true
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"services.toml": servicesTOML,
		"chats.toml":    chatsTOML,
	})
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)

	with := cfg.Commands.Chats["withsummary"]
	assert.Equal(t, "auto", with.ReasoningSummary, "reasoningsummary should load from chats.toml")
	assert.Equal(t, "medium", with.ReasoningEffort, "reasoningeffort should still load alongside reasoningsummary")

	without := cfg.Commands.Chats["withoutsummary"]
	assert.Empty(t, without.ReasoningSummary, "reasoningsummary should default to empty (not requested)")
}

func TestRegisterCommandsLocked_TriggerCollisions(t *testing.T) {
	if logger == nil {
		logger = logxi.New("test")
		logger.SetLevel(logxi.LevelAll)
	}

	t.Run("canonical-alias collision between chats returns error", func(t *testing.T) {
		cmds := Commands{
			Chats: map[string]AIConfig{
				"chat1": {Name: "chat1", Aliases: []string{"shared"}},
				"chat2": {Name: "chat2", Aliases: []string{"shared"}},
			},
		}
		err := registerCommandsLocked(cmds)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "shared")
		assert.Contains(t, err.Error(), "conflicts")
	})

	t.Run("canonical name collision returns error", func(t *testing.T) {
		cmds := Commands{
			Completions: map[string]AIConfig{
				"shared": {Name: "shared"},
			},
			Chats: map[string]AIConfig{
				"shared": {Name: "shared"},
			},
		}
		err := registerCommandsLocked(cmds)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "shared")
	})

	t.Run("cross-section canonical collision error includes both sections", func(t *testing.T) {
		cmds := Commands{
			Completions: map[string]AIConfig{
				"shared": {Name: "shared"},
			},
			Chats: map[string]AIConfig{
				"shared": {Name: "shared"},
			},
		}
		err := registerCommandsLocked(cmds)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "shared")
		assert.Contains(t, err.Error(), "completions")
		assert.Contains(t, err.Error(), "chats")
	})

	t.Run("tool name collides with chat alias returns error", func(t *testing.T) {
		cmds := Commands{
			Chats: map[string]AIConfig{
				"chat": {Name: "chat", Aliases: []string{"tool1"}},
			},
			Tools: map[string]MCPCommandConfig{
				"tool1": {Name: "tool1", MCP: "mcp", Tool: "test"},
			},
		}
		err := registerCommandsLocked(cmds)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tool1")
	})

	t.Run("valid commands with no collisions succeed", func(t *testing.T) {
		cmds := Commands{
			Completions: map[string]AIConfig{
				"comp1": {Name: "comp1"},
			},
			Chats: map[string]AIConfig{
				"chat1": {Name: "chat1", Aliases: []string{"gpt"}},
			},
		}
		err := registerCommandsLocked(cmds)
		require.NoError(t, err)
	})

	t.Run("error does not mutate configCmds", func(t *testing.T) {
		orig := configCmds
		cmds := Commands{
			Chats: map[string]AIConfig{
				"a": {Name: "a", Aliases: []string{"dup"}},
				"b": {Name: "b", Aliases: []string{"dup"}},
			},
		}
		_ = registerCommandsLocked(cmds)
		assert.Equal(t, orig, configCmds, "configCmds should not be mutated on error")
	})
}

func TestIsNetworkCommandDisabled(t *testing.T) {
	tests := []struct {
		name     string
		disabled []string
		cmd      string
		expect   bool
	}{
		{"empty list", nil, "qwen", false},
		{"command in list", []string{"qwen", "zimage"}, "qwen", true},
		{"command not in list", []string{"qwen", "zimage"}, "grok", false},
		{"empty command name", []string{"qwen"}, "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := Network{DisabledCommands: tt.disabled}
			assert.Equal(t, tt.expect, isNetworkCommandDisabled(n, tt.cmd))
		})
	}
}

func TestLoadConfigDirNetworkDisabledCommands(t *testing.T) {
	t.Run("network with disabled_commands using builtin names", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
disabled_commands = ["stop", "help"]
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		cfg := loadConfigDirOrDie(dir)
		net := cfg.Networks["testnet"]
		assert.Equal(t, []string{"stop", "help"}, net.DisabledCommands)
	})

	t.Run("network without disabled_commands defaults to nil", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		cfg := loadConfigDirOrDie(dir)
		net := cfg.Networks["testnet"]
		assert.Nil(t, net.DisabledCommands)
	})
}

// TestLoadConfigDirCommandDisabledFlag pins the `disabled = true` command
// switch: the entry is dropped at load time from its section map while
// siblings load untouched, and the dropped names — canonical AND aliases —
// are recorded in Commands.Disabled for validateNetworkDisabledCommands'
// exemption.
func TestLoadConfigDirCommandDisabledFlag(t *testing.T) {
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": testGeneratorsServices,
		"chats.toml": `
[deadchat]
service = "svc"
disabled = true
aliases = ["deadalias"]

[livechat]
service = "svc"
`,
		"completions.toml": `
[deadcomp]
service = "svc"
disabled = true

[livecomp]
service = "svc"
`,
		"generators.toml": `
[deadgen]
service = "svc"
disabled = true
prompt = "p"

[livegen]
service = "svc"
prompt = "p"
`,
	})
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)

	assert.NotContains(t, cfg.Commands.Chats, "deadchat", "disabled chat must be dropped at load")
	assert.Contains(t, cfg.Commands.Chats, "livechat")
	assert.NotContains(t, cfg.Commands.Completions, "deadcomp", "disabled completion must be dropped at load")
	assert.Contains(t, cfg.Commands.Completions, "livecomp")
	assert.NotContains(t, cfg.Commands.Generators, "deadgen", "disabled generator must be dropped at load")
	assert.Contains(t, cfg.Commands.Generators, "livegen")

	for _, name := range []string{"deadchat", "deadalias", "deadcomp", "deadgen"} {
		assert.True(t, cfg.Commands.Disabled[name], "Commands.Disabled must record %q", name)
	}
}

// TestLoadConfigDirCommandDisabledSkipsValidation pins that a disabled
// command skips validation entirely: an undefined service or a broken
// system template on a mothballed command must not block startup (keeping
// the block around while inert is the point of the switch), while the
// identical command enabled fails loudly.
func TestLoadConfigDirCommandDisabledSkipsValidation(t *testing.T) {
	newDir := func(disabled string) string {
		return createTestConfigDir(t, "", map[string]string{
			"services.toml": testGeneratorsServices,
			"chats.toml": `
[deadchat]
service = "undefined-service"
system = "{{.Broken"
disabled = ` + disabled + `
`,
		})
	}

	dir := newDir("true")
	defer os.RemoveAll(dir)
	cfg, err := loadConfigDir(dir)
	require.NoError(t, err, "disabled command must skip validation")
	assert.NotContains(t, cfg.Commands.Chats, "deadchat")

	liveDir := newDir("false")
	defer os.RemoveAll(liveDir)
	_, err = loadConfigDir(liveDir)
	require.Error(t, err, "enabled command with undefined service must fail the load")
}

// TestLoadConfigDirCommandDisabledSilencesNetworkEntry pins the exemption:
// a network's disabled_commands naming a globally-disabled command — by
// canonical name OR alias — loads cleanly (redundant, not a mistake), the
// same entry naming a live command keeps working as before.
func TestLoadConfigDirCommandDisabledSilencesNetworkEntry(t *testing.T) {
	mainTOML := `
[networks.testnet]
nick = "bot"
disabled_commands = ["deadchat", "deadalias", "livechat"]
[[networks.testnet.servers]]
host = "irc.example.com"
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"services.toml": testGeneratorsServices,
		"chats.toml": `
[deadchat]
service = "svc"
disabled = true
aliases = ["deadalias"]

[livechat]
service = "svc"
`,
	})
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err, "network disabled_commands entries naming disabled commands must not error")
	assert.True(t, cfg.Commands.Disabled["deadchat"])
	assert.True(t, cfg.Commands.Disabled["deadalias"])
}

// TestLoadConfigDirNetworkDisabledCommandsGenerators pins that LIVE
// generator names are valid in a network's disabled_commands: the
// runtime dispatcher has always honored the flag for generators (the
// config-command match path applies isNetworkCommandDisabled to every
// command kind), but the load-time known set omitted them — an admin
// could not express a per-network generator disable without killing
// startup. Generator aliases behave like chat aliases: rejected with
// the "use the canonical name" error, not "not a known command".
func TestLoadConfigDirNetworkDisabledCommandsGenerators(t *testing.T) {
	base := func(disabledCommands string) string {
		return `
[networks.testnet]
nick = "bot"
disabled_commands = [` + disabledCommands + `]
[[networks.testnet.servers]]
host = "irc.example.com"
`
	}
	files := func(mainTOML string) string {
		return createTestConfigDir(t, mainTOML, map[string]string{
			"services.toml": testGeneratorsServices,
			"generators.toml": `
[summary]
service = "svc"
prompt = "p"
aliases = ["sum"]
`,
		})
	}

	t.Run("live generator name loads", func(t *testing.T) {
		dir := files(base(`"summary"`))
		defer os.RemoveAll(dir)

		_, err := loadConfigDir(dir)
		require.NoError(t, err, "a live generator canonical name must be valid in disabled_commands")
	})

	t.Run("generator alias rejected with canonical-name error", func(t *testing.T) {
		dir := files(base(`"sum"`))
		defer os.RemoveAll(dir)

		_, err := loadConfigDir(dir)
		require.Error(t, err, "a generator alias must error like chat aliases do")
		assert.Contains(t, err.Error(), `"sum" is an alias of "summary"`)
		assert.Contains(t, err.Error(), "use the canonical name")
	})

	// Cross-commit interaction with the `disabled = true` switch: a
	// globally-disabled generator's names must be exempt via
	// Commands.Disabled (the exemption runs before the known check), even
	// though a LIVE generator is now known. Pins the ordering — the drop
	// happens in validateCommands, which runs before this validator on
	// both the startup and reload paths.
	t.Run("disabled generator names stay exempt", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
disabled_commands = ["deadgen", "deadgenalias"]
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, map[string]string{
			"services.toml": testGeneratorsServices,
			"generators.toml": `
[deadgen]
service = "svc"
disabled = true
aliases = ["deadgenalias"]
prompt = "p"
`,
		})
		defer os.RemoveAll(dir)

		_, err := loadConfigDir(dir)
		require.NoError(t, err, "names of a globally-disabled generator must not error in disabled_commands")
	})
}

// TestDisabledCommandNotRegistered pins the user-visible end of the
// switch: after load + registration, a disabled command's trigger and its
// aliases are not dispatchable while siblings are.
func TestDisabledCommandNotRegistered(t *testing.T) {
	if logger == nil {
		logger = logxi.New("test")
		logger.SetLevel(logxi.LevelAll)
	}

	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": testGeneratorsServices,
		"chats.toml": `
[deadchat]
service = "svc"
disabled = true
aliases = ["deadalias"]

[livechat]
service = "svc"
aliases = ["livealias"]
`,
	})
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	require.NoError(t, registerCommandsLocked(cfg.Commands))

	assert.NotContains(t, configCmds, "deadchat")
	assert.NotContains(t, configCmds, "deadalias")
	assert.Contains(t, configCmds, "livechat")
	assert.Contains(t, configCmds, "livealias")
}

func TestRegisterCommandsLocked_PopulatesConfigCmdNames(t *testing.T) {
	if logger == nil {
		logger = logxi.New("test")
		logger.SetLevel(logxi.LevelAll)
	}

	cmds := Commands{
		Completions: map[string]AIConfig{
			"comp1": {Name: "comp1"},
		},
		Chats: map[string]AIConfig{
			"chat1": {Name: "chat1"},
		},
		Tools: map[string]MCPCommandConfig{
			"tool1": {Name: "tool1", MCP: "mcp", Tool: "test"},
		},
	}
	err := registerCommandsLocked(cmds)
	require.NoError(t, err)

	commandsMutex.RLock()
	defer commandsMutex.RUnlock()

	assert.Equal(t, "comp1", configCmdNames["comp1"])
	assert.Equal(t, "chat1", configCmdNames["chat1"])
	assert.Equal(t, "tool1", configCmdNames["tool1"])
	assert.Len(t, configCmdNames, 3)
}

func TestRegisterCommandsLocked_AliasesCreateDispatchEntries(t *testing.T) {
	if logger == nil {
		logger = logxi.New("test")
		logger.SetLevel(logxi.LevelAll)
	}

	cmds := Commands{
		Completions: map[string]AIConfig{
			"comp1": {Name: "comp1", Service: "svc"},
		},
		Chats: map[string]AIConfig{
			"chat1": {Name: "chat1", Aliases: []string{"gpt", "ask"}, Service: "svc"},
		},
		Tools: map[string]MCPCommandConfig{
			"tool1": {Name: "tool1", MCP: "mcp", Tool: "test"},
		},
	}
	err := registerCommandsLocked(cmds)
	require.NoError(t, err)

	commandsMutex.RLock()
	defer commandsMutex.RUnlock()

	assert.NotNil(t, configCmds["comp1"], "comp1 trigger")
	assert.NotNil(t, configCmds["chat1"], "chat1 trigger")
	assert.NotNil(t, configCmds["gpt"], "gpt alias trigger")
	assert.NotNil(t, configCmds["ask"], "ask alias trigger")
	assert.NotNil(t, configCmds["tool1"], "tool1 trigger")

	assert.Equal(t, "comp1", configCmdNames["comp1"])
	assert.Equal(t, "chat1", configCmdNames["chat1"])
	assert.Equal(t, "chat1", configCmdNames["gpt"])
	assert.Equal(t, "chat1", configCmdNames["ask"])
	assert.Equal(t, "tool1", configCmdNames["tool1"])

	assert.True(t, chatCmds["chat1"])
	assert.True(t, chatCmds["gpt"])
	assert.True(t, chatCmds["ask"])
}

func TestHandleTrigger_AliasDispatchesToCanonical(t *testing.T) {
	if logger == nil {
		logger = logxi.New("test")
		logger.SetLevel(logxi.LevelAll)
	}

	cmds := Commands{
		Chats: map[string]AIConfig{
			"mychat": {Name: "mychat", Aliases: []string{"gpt"}, Service: "svc", Model: "m"},
		},
	}
	err := registerCommandsLocked(cmds)
	require.NoError(t, err)

	commandsMutex.RLock()
	defer commandsMutex.RUnlock()

	assert.Equal(t, "mychat", configCmdNames["gpt"])
	assert.NotNil(t, configCmds["gpt"])
	assert.NotNil(t, configCmds["mychat"])
	assert.True(t, configCmdTakesArgs["gpt"])
	assert.True(t, configCmdTakesArgs["mychat"])
}

func TestSplitFirstWord(t *testing.T) {
	tests := []struct {
		input   string
		word    string
		rest    string
		hasArgs bool
	}{
		{"chat hello world", "chat", "hello world", true},
		{"chat", "chat", "", false},
		{"chat ", "chat", "", false},
		{"chat  hello", "chat", "hello", true},
		{"gpt what is ai", "gpt", "what is ai", true},
		{"", "", "", false},
		{"  leading", "", "leading", true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			w, r, h := splitFirstWord(tt.input)
			assert.Equal(t, tt.word, w, "word")
			assert.Equal(t, tt.rest, r, "rest")
			assert.Equal(t, tt.hasArgs, h, "hasArgs")
		})
	}
}

func TestHandleTrigger_DisabledCommandReturnsEarly(t *testing.T) {
	if logger == nil {
		logger = logxi.New("test")
		logger.SetLevel(logxi.LevelAll)
	}

	cmds := Commands{
		Chats: map[string]AIConfig{
			"mychat": {Name: "mychat", Service: "svc", Model: "m"},
		},
	}
	err := registerCommandsLocked(cmds)
	require.NoError(t, err)

	network := Network{
		Name:             "testnet",
		Trigger:          ".",
		DisabledCommands: []string{"mychat"},
	}

	client := girc.New(girc.Config{
		Server: "localhost",
		Port:   6667,
		Nick:   "testbot",
	})

	event := girc.Event{
		Source: &girc.Source{Name: "testuser", Ident: "u", Host: "h"},
		Params: []string{"#test"},
	}

	stripped := "mychat hello world"

	assert.NotPanics(t, func() {
		handleTrigger(network, client, event, "#test", ".mychat hello world", stripped)
	}, "disabled command should return early before reaching DB/client code")
}

func TestHandleTrigger_DisabledBuiltinCommand(t *testing.T) {
	if logger == nil {
		logger = logxi.New("test")
		logger.SetLevel(logxi.LevelAll)
	}

	network := Network{
		Name:             "testnet",
		Trigger:          ".",
		DisabledCommands: []string{"stop"},
	}

	client := girc.New(girc.Config{
		Server: "localhost",
		Port:   6667,
		Nick:   "testbot",
	})

	event := girc.Event{
		Source: &girc.Source{Name: "testuser", Ident: "u", Host: "h"},
		Params: []string{"#test"},
	}

	stripped := "stop"

	assert.NotPanics(t, func() {
		handleTrigger(network, client, event, "#test", ".stop", stripped)
	}, "disabled builtin should return early before reaching DB/client code")
}

func TestLoadConfigDirDisabledCommandsValidation(t *testing.T) {
	t.Run("valid disabled_commands loads successfully", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
disabled_commands = ["mychat"]
[[networks.testnet.servers]]
host = "irc.example.com"
`
		chatsTOML := `
[mychat]
service = "svc"
model = "m"
`
		servicesTOML := `
[svc]
api_base = "http://localhost"
api_key = "test"
`
		dir := createTestConfigDir(t, mainTOML, map[string]string{
			"chats.toml":    chatsTOML,
			"services.toml": servicesTOML,
		})
		defer os.RemoveAll(dir)

		cfg, err := loadConfigDir(dir)
		require.NoError(t, err)
		net := cfg.Networks["testnet"]
		assert.Equal(t, []string{"mychat"}, net.DisabledCommands)
	})

	t.Run("unknown command in disabled_commands returns error", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
disabled_commands = ["nonexistent"]
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		_, err := loadConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "disabled_commands")
		assert.Contains(t, err.Error(), "nonexistent")
		assert.Contains(t, err.Error(), "not a known command")
	})

	t.Run("builtin name in disabled_commands is valid", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
disabled_commands = ["stop", "help"]
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)

		_, err := loadConfigDir(dir)
		require.NoError(t, err)
	})
}

func TestLoadReloadableDirDisabledCommands(t *testing.T) {
	t.Run("reload validates disabled_commands against new commands", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
disabled_commands = ["mychat", "removed"]
[[networks.testnet.servers]]
host = "irc.example.com"
`
		servicesTOML := `
[svc]
api_base = "http://localhost"
api_key = "test"
`
		chatsWithBothTOML := `
[mychat]
service = "svc"
model = "m"

[removed]
service = "svc"
model = "m"
`
		chatsWithoutRemovedTOML := `
[mychat]
service = "svc"
model = "m"
`
		dir := createTestConfigDir(t, mainTOML, map[string]string{
			"chats.toml":    chatsWithBothTOML,
			"services.toml": servicesTOML,
		})
		defer os.RemoveAll(dir)

		cfg, err := loadConfigDir(dir)
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "chats.toml"), []byte(chatsWithoutRemovedTOML), 0644))

		err = loadReloadableDir(dir, &cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "disabled_commands")
		assert.Contains(t, err.Error(), "removed")
		assert.Contains(t, err.Error(), "not a known command")
	})

	t.Run("reload succeeds when disabled_commands all valid", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
disabled_commands = ["mychat"]
[[networks.testnet.servers]]
host = "irc.example.com"
`
		servicesTOML := `
[svc]
api_base = "http://localhost"
api_key = "test"
`
		chatsTOML := `
[mychat]
service = "svc"
model = "m"
`
		dir := createTestConfigDir(t, mainTOML, map[string]string{
			"chats.toml":    chatsTOML,
			"services.toml": servicesTOML,
		})
		defer os.RemoveAll(dir)

		cfg, err := loadConfigDir(dir)
		require.NoError(t, err)

		err = loadReloadableDir(dir, &cfg)
		require.NoError(t, err)
	})
}

func TestLoadConfigDirDisabledCommandsRejectsAlias(t *testing.T) {
	mainTOML := `
[networks.testnet]
nick = "bot"
disabled_commands = ["gpt"]
[[networks.testnet.servers]]
host = "irc.example.com"
`
	servicesTOML := `
[svc]
api_base = "http://localhost"
api_key = "test"
`
	chatsTOML := `
[chat]
service = "svc"
aliases = ["gpt", "ask"]
`
	dir := createTestConfigDir(t, mainTOML, map[string]string{
		"chats.toml":    chatsTOML,
		"services.toml": servicesTOML,
	})
	defer os.RemoveAll(dir)

	_, err := loadConfigDir(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disabled_commands")
	assert.Contains(t, err.Error(), "gpt")
	assert.Contains(t, err.Error(), "alias")
	assert.Contains(t, err.Error(), "chat")
}

func TestDisabledCanonicalBlocksAliases(t *testing.T) {
	if logger == nil {
		logger = logxi.New("test")
		logger.SetLevel(logxi.LevelAll)
	}

	cmds := Commands{
		Chats: map[string]AIConfig{
			"chat": {Name: "chat", Aliases: []string{"gpt", "ask"}, Service: "svc", Model: "m"},
		},
	}
	err := registerCommandsLocked(cmds)
	require.NoError(t, err)

	commandsMutex.RLock()
	defer commandsMutex.RUnlock()

	network := Network{DisabledCommands: []string{"chat"}}

	assert.True(t, isNetworkCommandDisabled(network, configCmdNames["chat"]))
	assert.True(t, isNetworkCommandDisabled(network, configCmdNames["gpt"]))
	assert.True(t, isNetworkCommandDisabled(network, configCmdNames["ask"]))
}

func TestLoadConfigDirLoggingDefaults(t *testing.T) {
	mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	dir := createTestConfigDir(t, mainTOML, nil)
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)
	logging := cfg.Logging
	assert.False(t, logging.Enabled, "Enabled should default to false")
	assert.Equal(t, "data/logs", logging.Dir, "Dir should default to data/logs")
	assert.Equal(t, "monthly", logging.Rotation, "Rotation should default to monthly")
	assert.Equal(t, 10000, logging.BufferSize, "BufferSize should default to 10000")
	assert.Equal(t, 500, logging.BatchSize, "BatchSize should default to 500")
	assert.Equal(t, 2*time.Second, logging.FlushInterval, "FlushInterval should default to 2s")
}

func TestLoadConfigDirLoggingEnabled(t *testing.T) {
	mainTOML := `
[logging]
enabled = true
dir = "custom/logs"
rotation = "yearly"
buffer_size = 5000
batch_size = 200
flush_interval = "5s"

[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
	dir := createTestConfigDir(t, mainTOML, nil)
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)
	logging := cfg.Logging
	assert.True(t, logging.Enabled, "Enabled should be true")
	assert.Equal(t, "custom/logs", logging.Dir, "Dir should be custom/logs")
	assert.Equal(t, "yearly", logging.Rotation, "Rotation should be yearly")
	assert.Equal(t, 5000, logging.BufferSize, "BufferSize should be 5000")
	assert.Equal(t, 200, logging.BatchSize, "BatchSize should be 200")
	assert.Equal(t, 5*time.Second, logging.FlushInterval, "FlushInterval should be 5s")
}

func TestMentionSpamConfigDefaults(t *testing.T) {
	dir := createTestConfigDir(t, "", nil)
	defer os.RemoveAll(dir)
	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	assert.Equal(t, 2, cfg.MentionSpam.Threshold)
}

func TestToolOutputTemplateValidation(t *testing.T) {
	tests := []struct {
		name    string
		toml    string
		wantErr bool
		errMsg  string
	}{
		{
			name: "ValidTemplate",
			toml: `
[test]
mcp = "srv"
tool = "my_tool"
sync = true
template = "Result: {{.example}}"
`,
			wantErr: false,
		},
		{
			name: "ValidTemplateWithTable",
			toml: `
[test]
mcp = "srv"
tool = "my_tool"
sync = true
template = "{{table .items \"name,age\"}}"
`,
			wantErr: false,
		},
		{
			name: "InvalidTemplateSyntax",
			toml: `
[test]
mcp = "srv"
tool = "my_tool"
sync = true
template = "{{.unclosed"
`,
			wantErr: true,
			errMsg:  "template parse error",
		},
		{
			name: "UnknownFunction",
			toml: `
[test]
mcp = "srv"
tool = "my_tool"
sync = true
template = "{{.example | unknownFunc}}"
`,
			wantErr: true,
			errMsg:  "template parse error",
		},
		{
			name: "NoTemplate",
			toml: `
[test]
mcp = "srv"
tool = "my_tool"
sync = true
`,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := createTestConfigDir(t, `trigger = "!"
[networks.test]
server = "irc.test.net"
channels = ["#test"]`, map[string]string{
				"mcps.toml":  "[srv]\ntransport = \"stdio\"\ncommand = \"echo\"\ntimeout = \"30s\"",
				"tools.toml": tt.toml,
			})
			defer os.RemoveAll(dir)
			_, err := loadConfigDir(dir)
			if tt.wantErr {
				assert.Error(t, err)
				if tt.errMsg != "" {
					assert.Contains(t, err.Error(), tt.errMsg)
				}
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestShouldAutoRejoin(t *testing.T) {
	tests := []struct {
		name string
		net  *bool
		ch   *bool
		want bool
	}{
		{"default true when both unset", nil, nil, true},
		{"network true", boolPtr(true), nil, true},
		{"network false", boolPtr(false), nil, false},
		{"channel overrides network to true", boolPtr(false), boolPtr(true), true},
		{"channel overrides network to false", boolPtr(true), boolPtr(false), false},
		{"channel set when network nil", nil, boolPtr(false), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			net := &Network{AutoRejoin: tt.net}
			ch := ChannelConfig{AutoRejoin: tt.ch}
			assert.Equal(t, tt.want, shouldAutoRejoin(net, ch))
		})
	}
}

func TestAutoRejoinDelay(t *testing.T) {
	t.Run("defaults to 3s when unset", func(t *testing.T) {
		assert.Equal(t, 3*time.Second, autoRejoinDelay(&Network{}))
	})
	t.Run("uses configured delay", func(t *testing.T) {
		d := 10 * time.Second
		assert.Equal(t, 10*time.Second, autoRejoinDelay(&Network{AutoRejoinDelay: &d}))
	})
}

func TestLoadConfigDirNetworkAutoRejoin(t *testing.T) {
	t.Run("nil when unset (default-on via helper)", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)
		net := loadConfigDirOrDie(dir).Networks["testnet"]
		assert.Nil(t, net.AutoRejoin)
		assert.Nil(t, net.AutoRejoinDelay)
	})
	t.Run("parses network + channel settings", func(t *testing.T) {
		mainTOML := `
[networks.testnet]
nick = "bot"
auto_rejoin = false
auto_rejoin_delay = "10s"
[[networks.testnet.servers]]
host = "irc.example.com"
[networks.testnet.channels."#x"]
auto_rejoin = true
`
		dir := createTestConfigDir(t, mainTOML, nil)
		defer os.RemoveAll(dir)
		net := loadConfigDirOrDie(dir).Networks["testnet"]
		require.NotNil(t, net.AutoRejoin)
		assert.False(t, *net.AutoRejoin)
		require.NotNil(t, net.AutoRejoinDelay)
		assert.Equal(t, 10*time.Second, *net.AutoRejoinDelay)
		require.NotNil(t, net.Channels["#x"].AutoRejoin)
		assert.True(t, *net.Channels["#x"].AutoRejoin)
	})
}

const testGeneratorsServices = `
[svc]
baseurl = "http://localhost"
`

func TestLoadConfigDirGenerators(t *testing.T) {
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": testGeneratorsServices,
		"generators.toml": `
[summary]
service = "svc"
model = "qwen3"
description = "Summarize activity"
prompt = "Summarize the following channel activity."
system = "You are {{.BotNick}}."
[summary.log]
window = "12h"
events = ["PRIVMSG", "KICK"]
max_tokens = 30000

[fakenews]
service = "svc"
model = "qwen3"
description = "Fake news"
`,
	})
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)

	sum := cfg.Commands.Generators["summary"]
	require.NotNil(t, sum, "summary generator loaded")
	assert.Equal(t, "svc", sum.AIConfig.Service)
	assert.Equal(t, "summary", sum.AIConfig.Name, "Name set to section key")
	assert.Equal(t, "Summarize the following channel activity.", sum.Prompt)
	require.NotNil(t, sum.Log, "log block parsed")
	assert.Equal(t, "12h", sum.Log.Window)
	assert.Equal(t, []string{"PRIVMSG", "KICK"}, sum.Log.Events)
	assert.Equal(t, 30000, sum.Log.MaxTokens)
	require.NotNil(t, sum.AIConfig.SystemTmpl, "system template parsed like chats")

	fn := cfg.Commands.Generators["fakenews"]
	require.NotNil(t, fn, "fakenews generator loaded")
	assert.Nil(t, fn.Log, "no log block -> nil")
}

func TestLoadConfigDirRejectsLogRangeFields(t *testing.T) {
	// from/to are TOOL ARGUMENTS (query_channel_logs range mode), never
	// config fields — a static range in [name.log] would be a mistake
	// (config windows are relative). Load must reject them loudly.
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": testGeneratorsServices,
		"generators.toml": `
[summary]
service = "svc"
prompt = "p"

[summary.log]
window = "24h"
from = "2026-10-06 18:00"
`,
	})
	defer os.RemoveAll(dir)

	_, err := loadConfigDir(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "commands.generators.summary log")
	assert.Contains(t, err.Error(), "tool arguments")
}

// TestLoadConfigDirRejectsBlankPrompt pins the load-time check for
// whitespace-only prompts: prompt is optional (absent = args required),
// but a non-empty blank one is an admin typo that would silently grant
// optional-args dispatch and send a garbage user message.
func TestLoadConfigDirRejectsBlankPrompt(t *testing.T) {
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": testGeneratorsServices,
		"generators.toml": `
[headlies]
service = "svc"
prompt = "   "
`,
	})
	defer os.RemoveAll(dir)

	_, err := loadConfigDir(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "commands.generators.headlies")
	assert.Contains(t, err.Error(), "prompt")
}

func TestLoadConfigDirGeneratorsMissingFileOK(t *testing.T) {
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": testGeneratorsServices,
	})
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	assert.Empty(t, cfg.Commands.Generators)
}

// TestLoadConfigDirGeneratorsRespondTool pins the respond_tool config
// gate: true loads, absent stays false (the tool is opt-in per
// generator). Mirrors TestLoadConfigDirGenerators' service-block shape —
// generators load from generators.toml with top-level section keys.
func TestLoadConfigDirGeneratorsRespondTool(t *testing.T) {
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": testGeneratorsServices,
		"generators.toml": `
[responder]
service = "svc"
model = "m"
respond_tool = true
prompt = "p"

[summary]
service = "svc"
model = "qwen3"
prompt = "s"
`,
	})
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	assert.True(t, cfg.Commands.Generators["responder"].RespondTool)
	assert.False(t, cfg.Commands.Generators["summary"].RespondTool, "default false")
}

func TestLoadConfigDirGeneratorsLogDefaults(t *testing.T) {
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": testGeneratorsServices,
		"generators.toml": `
[g]
service = "svc"
[g.log]
`,
	})
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	log := cfg.Commands.Generators["g"].Log
	require.NotNil(t, log)
	assert.Equal(t, "24h", log.Window)
	assert.Equal(t, 60000, log.MaxTokens)
	assert.Equal(t, []string{"PRIVMSG", "NOTICE", "TOPIC", "KICK"}, log.Events)
}

// TestLoadConfigDirGeneratorsWindowDaySuffix pins the I1 fix: the window is a
// duration STRING parsed with parseWindowDuration's grammar (d suffix +
// compound units), not a TOML time.Duration — `window = "7d"` used to die
// with a raw time.ParseDuration decode error at startup.
func TestLoadConfigDirGeneratorsWindowDaySuffix(t *testing.T) {
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": testGeneratorsServices,
		"generators.toml": `
[weekly]
service = "svc"
model = "qwen3"
description = "Weekly digest"
[weekly.log]
window = "7d"
`,
	})
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err, "d-suffix windows must load (parseWindowDuration grammar, not time.ParseDuration)")

	log := cfg.Commands.Generators["weekly"].Log
	require.NotNil(t, log)
	assert.Equal(t, "7d", log.Window)
	w, err := log.windowDuration()
	require.NoError(t, err)
	assert.Equal(t, 168*time.Hour, w)
}

func TestLoadConfigDirRejectsInvalidGenerators(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		wantErr string // optional substring asserted on the error; empty = any error
	}{
		{"bad service", `
[g]
service = "missing"
`, ""},
		{"bad event", `
[g]
service = "svc"
[g.log]
events = ["PRIVMSG", "WALLOPS"]
`, ""},
		{"negative window", `
[g]
service = "svc"
[g.log]
window = "-5h"
`, "window"},
		{"negative max tokens", `
[g]
service = "svc"
[g.log]
max_tokens = -1
`, ""},
		{"bad system template", `
[g]
service = "svc"
system = "{{.Unclosed"
`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := createTestConfigDir(t, "", map[string]string{
				"services.toml":   testGeneratorsServices,
				"generators.toml": tc.toml,
			})
			defer os.RemoveAll(dir)
			_, err := loadConfigDir(dir)
			require.Error(t, err)
			if tc.wantErr != "" {
				// "negative window" is rejected at validation (not TOML
				// decode) with a message naming the window.
				assert.Contains(t, err.Error(), tc.wantErr)
			}
		})
	}
}

// TestAIConfigApplyDefaults_BBCode pins the bbcode cascade
// (command > service > default false). Opt-in per command/service.
func TestAIConfigApplyDefaults_BBCode(t *testing.T) {
	tests := []struct {
		name string
		cfg  AIConfig
		svc  Service
		want bool
	}{
		{name: "unset everywhere defaults to false", cfg: AIConfig{}, svc: Service{}, want: false},
		{name: "service value inherited", cfg: AIConfig{}, svc: Service{BBCode: boolPtr(true)}, want: true},
		{name: "command beats service", cfg: AIConfig{BBCode: boolPtr(false)}, svc: Service{BBCode: boolPtr(true)}, want: false},
		{name: "command true beats service false", cfg: AIConfig{BBCode: boolPtr(true)}, svc: Service{BBCode: boolPtr(false)}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.ApplyDefaults(tt.svc)
			require.NotNil(t, cfg.BBCode, "ApplyDefaults materializes the default")
			assert.Equal(t, tt.want, *cfg.BBCode)
			assert.Equal(t, tt.want, bbcodeEnabled(cfg), "resolver reads the materialized value")
		})
	}
}

// TestLoadConfigDirBBCode loads the flag from chats.toml and services.toml.
func TestLoadConfigDirBBCode(t *testing.T) {
	dir := createTestConfigDir(t, `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`, map[string]string{
		"services.toml": `
[localsvc]
type = "llama"
baseurl = "http://localhost:1"
[bbSvc]
baseurl = "http://localhost:2"
bbcode = true
`,
		"chats.toml": `
[plain]
service = "localsvc"
model = "m"
[marked]
service = "localsvc"
model = "m"
bbcode = true
[inherit]
service = "bbSvc"
model = "m"
`,
	})

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)

	plain := cfg.Commands.Chats["plain"]
	plain.ApplyDefaults(cfg.Services["localsvc"])
	assert.False(t, bbcodeEnabled(plain), "unset command on plain service stays off")

	marked := cfg.Commands.Chats["marked"]
	marked.ApplyDefaults(cfg.Services["localsvc"])
	assert.True(t, bbcodeEnabled(marked), "command-level bbcode = true")

	inherit := cfg.Commands.Chats["inherit"]
	inherit.ApplyDefaults(cfg.Services["bbSvc"])
	assert.True(t, bbcodeEnabled(inherit), "service-level bbcode inherited")
}

// TestLoadConfigDirBBCodeStylesIgnored: the bbcode_styles knob is DELETED
// (toggles dropped with it, Nov 2026) — old configs carrying the line must
// still load (unknown TOML keys are ignored) and the command is an ordinary
// bbcode = true command: permanently color-only, toggle tags verbatim. The
// reflect assertions pin the deletion at the type level so a reintroduced
// field fails loudly here rather than silently half-loading.
func TestLoadConfigDirBBCodeStylesIgnored(t *testing.T) {
	_, found := reflect.TypeOf(AIConfig{}).FieldByName("BBCodeStyles")
	assert.False(t, found, "AIConfig.BBCodeStyles is deleted")
	_, found = reflect.TypeOf(Service{}).FieldByName("BBCodeStyles")
	assert.False(t, found, "Service.BBCodeStyles is deleted")

	dir := createTestConfigDir(t, `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`, map[string]string{
		"services.toml": `
[localsvc]
baseurl = "http://localhost:1"
`,
		"chats.toml": `
[stylescmd]
regex = "styles"
service = "localsvc"
model = "m"
bbcode = true
bbcode_styles = true
`,
	})

	cfg, err := loadConfigDir(dir) // unknown key: loads fine
	require.NoError(t, err)

	cmd := cfg.Commands.Chats["stylescmd"]
	require.NotNil(t, cmd)
	cmd.ApplyDefaults(cfg.Services["localsvc"])
	assert.True(t, bbcodeEnabled(cmd), "bbcode = true still materializes")

	// The pipeline is permanently color-only regardless of the stale
	// bbcode_styles line: [b] stays verbatim, colors translate.
	assert.Equal(t, "[b]x[/b] \x0304red\x03",
		markdowntoirc.TranslateBBCode("[b]x[/b] [color=red]red[/color]", nil))
}

// TestLoadConfigDirRejectsBadModelsMax pins the service-level validation
// branch: a models_max below -1 fails the config load naming the service.
func TestLoadConfigDirRejectsBadModelsMax(t *testing.T) {
	dir := createTestConfigDir(t, "", map[string]string{
		"services.toml": `
[localsvc]
type = "llama"
baseurl = "http://localhost:8000/v1"
models_max = -2
`,
	})
	defer os.RemoveAll(dir)

	_, err := loadConfigDir(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "models_max")
	assert.Contains(t, err.Error(), "localsvc")
}

// TestLoadConfigDirAcceptsModelsMax pins the accepted models_max domain:
// -1 (off), 0 (auto), and positive capacities all load.
func TestLoadConfigDirAcceptsModelsMax(t *testing.T) {
	for _, v := range []string{"-1", "0", "1", "3"} {
		dir := createTestConfigDir(t, "", map[string]string{
			"services.toml": `
[localsvc]
type = "llama"
baseurl = "http://localhost:8000/v1"
models_max = ` + v + `
`,
		})
		cfg, err := loadConfigDir(dir)
		require.NoError(t, err, "models_max = %s must load", v)
		require.Contains(t, cfg.Services, "localsvc")
		os.RemoveAll(dir)
	}
}

func TestLoadConfigDirWebsite(t *testing.T) {
	dir := createTestConfigDir(t, `
[website]
url = "https://sessions.example.com"
`, nil)
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	assert.Equal(t, "https://sessions.example.com", cfg.Website.URL)
}

func TestWebsiteURLEmptyByDefault(t *testing.T) {
	dir := createTestConfigDir(t, "", nil)
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	assert.Equal(t, "", cfg.Website.URL)
}

func TestNetworkConnectCommands(t *testing.T) {
	t.Run("parses and survives ApplyDefaults", func(t *testing.T) {
		dir := createTestConfigDir(t, `
trigger = "."
[[networks.gamesurge.servers]]
host = "irc.gamesurge.net"
ssl = true
[networks.gamesurge]
nick = "dave"
connect_commands = ["PRIVMSG AuthServ@Services.GameSurge.net :AUTH user pass"]
`, nil)
		cfg, err := loadConfigDir(dir)
		require.NoError(t, err)
		net := cfg.Networks["gamesurge"]
		assert.Equal(t, []string{"PRIVMSG AuthServ@Services.GameSurge.net :AUTH user pass"}, net.ConnectCommands)
	})

	t.Run("empty entry rejected", func(t *testing.T) {
		dir := createTestConfigDir(t, `
trigger = "."
[networks.x]
nick = "dave"
connect_commands = ["PRIVMSG NickServ :IDENTIFY a", "  "]
`, nil)
		_, err := loadConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "connect_commands")
	})
}

func TestLoadConfigDirSoju(t *testing.T) {
	base := `
trigger = "."
[soju]
host = "bouncer.example.com"
user = "dave"
pass = "secret"
[networks.libera]
nick = "dave"
bouncer = true
[[networks.libera.servers]]
host = "irc.libera.chat"
ssl = true
[networks.direct]
nick = "dave"
[[networks.direct.servers]]
host = "irc.other.net"
ssl = true
`
	t.Run("valid parse + defaults", func(t *testing.T) {
		dir := createTestConfigDir(t, base, nil)
		cfg, err := loadConfigDir(dir)
		require.NoError(t, err)
		require.NotNil(t, cfg.Soju)
		assert.Equal(t, "bouncer.example.com", cfg.Soju.Host)
		assert.Equal(t, 6697, cfg.Soju.DialPort(), "port defaults to 6697")
		assert.True(t, cfg.Soju.UseTLS(), "ssl defaults to true")
		assert.True(t, cfg.Networks["libera"].IsBouncer())
		assert.False(t, cfg.Networks["direct"].IsBouncer(), "default is direct")
	})

	t.Run("bouncer without soju section rejected", func(t *testing.T) {
		dir := createTestConfigDir(t, `
trigger = "."
[networks.libera]
nick = "dave"
bouncer = true
`, nil)
		_, err := loadConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "libera")
	})

	t.Run("missing pass rejected", func(t *testing.T) {
		dir := createTestConfigDir(t, `
trigger = "."
[soju]
host = "bouncer.example.com"
user = "dave"
[networks.libera]
nick = "dave"
bouncer = true
`, nil)
		_, err := loadConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "[soju]")
	})

	t.Run("bouncer network without servers rejected", func(t *testing.T) {
		dir := createTestConfigDir(t, `
trigger = "."
[soju]
host = "bouncer.example.com"
user = "dave"
pass = "secret"
[networks.libera]
nick = "dave"
bouncer = true
`, nil)
		_, err := loadConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "libera", "error must name the network")
		assert.Contains(t, err.Error(), "servers", "error must explain the servers[0] purpose")
	})

	t.Run("name with slash rejected", func(t *testing.T) {
		dir := createTestConfigDir(t, `
trigger = "."
[soju]
host = "bouncer.example.com"
user = "dave"
pass = "x"
[networks."a/b"]
nick = "dave"
bouncer = true
`, nil)
		_, err := loadConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "a/b")
	})

	t.Run("disabled bouncer network is inert", func(t *testing.T) {
		dir := createTestConfigDir(t, `
trigger = "."
[networks.libera]
nick = "dave"
bouncer = true
enabled = false
`, nil)
		cfg, err := loadConfigDir(dir)
		require.NoError(t, err)
		require.Nil(t, cfg.Soju)
		assert.True(t, cfg.Networks["libera"].IsBouncer())
	})

	t.Run("soju section without bouncer networks loads", func(t *testing.T) {
		dir := createTestConfigDir(t, `
trigger = "."
[soju]
host = "bouncer.example.com"
user = "dave"
pass = "secret"
[networks.direct]
nick = "dave"
`, nil)
		cfg, err := loadConfigDir(dir)
		require.NoError(t, err)
		require.NotNil(t, cfg.Soju)
	})
}

func TestNetworkBouncerDial(t *testing.T) {
	soju := &SojuConfig{Host: "bnc.example.com", User: "dave", Pass: "pw"}

	t.Run("direct network returns nil", func(t *testing.T) {
		n := Network{Name: "libera"}
		assert.Nil(t, n.BouncerDial(soju))
	})

	t.Run("nil soju returns nil", func(t *testing.T) {
		n := Network{Name: "libera", Bouncer: boolPtr(true)}
		assert.Nil(t, n.BouncerDial(nil))
	})

	t.Run("bouncer network resolves with SASL username", func(t *testing.T) {
		n := Network{Name: "libera", Bouncer: boolPtr(true)}
		d := n.BouncerDial(soju)
		require.NotNil(t, d)
		assert.Equal(t, "bnc.example.com", d.Host)
		assert.Equal(t, 6697, d.Port)
		assert.True(t, d.Ssl)
		assert.Equal(t, "dave/libera@bot", d.SASLUser)
		assert.Equal(t, "pw", d.SASLPass)
	})

	t.Run("port and ssl overrides honored", func(t *testing.T) {
		off := false
		s := &SojuConfig{Host: "bnc.example.com", Port: 7000, Ssl: &off, User: "dave", Pass: "pw"}
		n := Network{Name: "libera", Bouncer: boolPtr(true)}
		d := n.BouncerDial(s)
		require.NotNil(t, d)
		assert.Equal(t, 7000, d.Port)
		assert.False(t, d.Ssl)
	})
}

func TestAIConfigApplyDefaults_LogTools(t *testing.T) {
	svcAll := Service{LogTools: boolPtr(true), LogToolsMaxTokens: 2000, LogToolsMaxResults: 5, LogToolsMaxContext: 2, LogToolsDefaultContext: intPtr(7), LogToolsWindow: "30m"}
	tests := []struct {
		name                     string
		cfg                      AIConfig
		svc                      Service
		logTools                 bool
		tokens, results, context int
		defaultContext           *int
		window                   string
	}{
		{"unset everywhere: the context knobs stay UNSET for the resolver", AIConfig{}, Service{}, false, 4000, 50, 0, nil, "1h"},
		{"service values inherited", AIConfig{}, svcAll, true, 2000, 5, 2, intPtr(7), "30m"},
		{"command beats service", AIConfig{LogTools: boolPtr(false), LogToolsMaxTokens: 9000, LogToolsMaxResults: 9, LogToolsMaxContext: 3, LogToolsDefaultContext: intPtr(4), LogToolsWindow: "2h"}, svcAll, false, 9000, 9, 3, intPtr(4), "2h"},
		{"an explicit default of 0 on the command is a value, not unset", AIConfig{LogToolsDefaultContext: intPtr(0)}, svcAll, true, 2000, 5, 2, intPtr(0), "30m"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.ApplyDefaults(tt.svc)
			require.NotNil(t, cfg.LogTools, "ApplyDefaults materializes the default")
			assert.Equal(t, tt.logTools, *cfg.LogTools)
			assert.Equal(t, tt.logTools, logToolsEnabled(cfg), "the resolver reads the materialized value")
			assert.Equal(t, tt.tokens, cfg.LogToolsMaxTokens, "LogToolsMaxTokens")
			assert.Equal(t, tt.results, cfg.LogToolsMaxResults, "LogToolsMaxResults")
			assert.Equal(t, tt.context, cfg.LogToolsMaxContext, "LogToolsMaxContext")
			assert.Equal(t, tt.window, cfg.LogToolsWindow, "LogToolsWindow")
			if tt.defaultContext == nil {
				assert.Nil(t, cfg.LogToolsDefaultContext, "LogToolsDefaultContext: ApplyDefaults cascades the service arm only — the root [logging] arm and the built-in are resolved by logToolsSettingsFor")
			} else {
				require.NotNil(t, cfg.LogToolsDefaultContext, "LogToolsDefaultContext")
				assert.Equal(t, *tt.defaultContext, *cfg.LogToolsDefaultContext, "LogToolsDefaultContext")
			}
			if cfg.LogToolsDefaultContext != nil && tt.svc.LogToolsDefaultContext != nil {
				assert.NotSame(t, tt.svc.LogToolsDefaultContext, cfg.LogToolsDefaultContext, "the command gets its own copy: the service's value must not be writable through it")
			}
		})
	}
}

// TestAIConfigApplyDefaults_LogToolsServiceLevelDefaultOff pins the middle
// level: a service-wide logtools_default_context = 0 is a VALUE (off) that
// inherits. The only place "0 is a value" is decided for an inherited level
// is ApplyDefaults' `>= 0` test — a slip to the other knobs' "`<= 0` means
// unset" pattern would silently turn a service-wide OFF into ten lines on
// every command using the service.
func TestAIConfigApplyDefaults_LogToolsServiceLevelDefaultOff(t *testing.T) {
	cfg := AIConfig{}
	cfg.ApplyDefaults(Service{LogToolsDefaultContext: intPtr(0)})
	require.NotNil(t, cfg.LogToolsDefaultContext, "a service-level 0 inherits as a value")
	assert.Equal(t, 0, *cfg.LogToolsDefaultContext)
	withLoggingContextKnobs(t, 50, intPtr(4))
	assert.Equal(t, 0, logToolsSettingsFor(cfg).EffectiveDefaultContext(), "...and stays off: the root default must not fill it in")
}

func TestLogToolsSettingsForHandBuiltConfigs(t *testing.T) {
	withLoggingContextKnobs(t, 0, nil)
	assert.Equal(t, logToolsSettings{MaxTokens: 4000, MaxResults: 50, MaxContext: 50, DefaultContext: 10, Window: "1h"}, logToolsSettingsFor(AIConfig{LogTools: boolPtr(true)}))
}

func TestLogToolsLoggingMismatch(t *testing.T) {
	assert.True(t, logToolsLoggingMismatch(AIConfig{LogTools: boolPtr(true)}, false))
	assert.False(t, logToolsLoggingMismatch(AIConfig{LogTools: boolPtr(true)}, true))
	assert.False(t, logToolsLoggingMismatch(AIConfig{}, false), "nil (hand-built) reads as off")
}

func TestLogToolsAvailableRequiresLoggingEnabled(t *testing.T) {
	withLoggingEnabled(t, false)
	assert.False(t, logToolsAvailable(AIConfig{LogTools: boolPtr(true)}))
	withLoggingEnabled(t, true)
	assert.True(t, logToolsAvailable(AIConfig{LogTools: boolPtr(true)}))
	assert.False(t, logToolsAvailable(AIConfig{LogTools: boolPtr(false)}))
}

// withLoggingEnabled swaps [logging] enabled for the test, restoring after.
func withLoggingEnabled(t *testing.T, enabled bool) {
	t.Helper()
	configMu.Lock()
	old := config.Logging.Enabled
	config.Logging.Enabled = enabled
	configMu.Unlock()
	t.Cleanup(func() {
		configMu.Lock()
		config.Logging.Enabled = old
		configMu.Unlock()
	})
}

// withLoggingContextKnobs swaps [logging]'s two log-tool context knobs for
// the test, restoring after (0 / nil = unset, so the built-ins apply).
func withLoggingContextKnobs(t *testing.T, maxContext int, defaultContext *int) {
	t.Helper()
	configMu.Lock()
	oldMax, oldDefault := config.Logging.LogToolsMaxContext, config.Logging.LogToolsDefaultContext
	config.Logging.LogToolsMaxContext, config.Logging.LogToolsDefaultContext = maxContext, defaultContext
	configMu.Unlock()
	t.Cleanup(func() {
		configMu.Lock()
		config.Logging.LogToolsMaxContext, config.Logging.LogToolsDefaultContext = oldMax, oldDefault
		configMu.Unlock()
	})
}

// TestLogToolsSettingsForRaceFree pins the resolver's lock discipline under
// the race detector (run with -race): logToolsSettingsFor reads the root
// [logging] arm from the LIVE config, so it must go through readConfig — an
// unguarded read would be a data race against a concurrent swap. This test
// can only FAIL under -race; without the detector it is a smoke test.
func TestLogToolsSettingsForRaceFree(t *testing.T) {
	withLoggingContextKnobs(t, 30, intPtr(4))
	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			configMu.Lock()
			config.Logging.LogToolsMaxContext = 20 + i%3
			config.Logging.LogToolsDefaultContext = intPtr(i % 5)
			configMu.Unlock()
		}
	}()
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		s := logToolsSettingsFor(AIConfig{})
		// Each field must be a value some writer state holds: the initial root
		// values (30 / 4) or one the goroutine wrote. (A torn PAIR can still look
		// legal — the race detector is the real check, not this assertion.)
		if !(s.MaxContext == 30 || (s.MaxContext >= 20 && s.MaxContext <= 22)) || s.DefaultContext < 0 || s.DefaultContext > 4 {
			t.Errorf("the resolver read a torn value: %+v", s)
		}
	}
	close(stop)
	writer.Wait()
}

// TestLogToolsSettingsForContextCascade pins the two context knobs' cascade,
// command > service > [logging] > built-in. ApplyDefaults materializes the
// command and service levels (and leaves both knobs UNSET when neither has a
// value — that is what lets a root value apply); the root arm is read here.
func TestLogToolsSettingsForContextCascade(t *testing.T) {
	withLoggingContextKnobs(t, 30, intPtr(4))
	tests := []struct {
		name       string
		cfg        AIConfig
		maxContext int
		defaultCtx int
		effective  int
	}{
		{"nothing set on the command: the root [logging] values apply", AIConfig{}, 30, 4, 4},
		{"command (or cascaded service) values beat the root", AIConfig{LogToolsMaxContext: 12, LogToolsDefaultContext: intPtr(9)}, 12, 9, 9},
		{"an explicit 0 on the command beats the root default", AIConfig{LogToolsDefaultContext: intPtr(0)}, 30, 0, 0},
		{"a default above the cap: the effective default is the cap", AIConfig{LogToolsMaxContext: 2}, 2, 4, 2},
		{"a negative hand-built value reads as unset, so the root applies", AIConfig{LogToolsMaxContext: -7, LogToolsDefaultContext: intPtr(-3)}, 30, 4, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := logToolsSettingsFor(tt.cfg)
			assert.Equal(t, tt.maxContext, s.MaxContext, "MaxContext")
			assert.Equal(t, tt.defaultCtx, s.DefaultContext, "DefaultContext")
			assert.Equal(t, tt.effective, s.EffectiveDefaultContext(), "EffectiveDefaultContext")
		})
	}

	withLoggingContextKnobs(t, 0, intPtr(0))
	off := logToolsSettingsFor(AIConfig{})
	assert.Equal(t, 50, off.MaxContext, "root cap unset: the built-in 50")
	assert.Equal(t, 0, off.DefaultContext, "a root default of 0 is explicit: no context lines unless the model asks")
	assert.Equal(t, 0, off.EffectiveDefaultContext())

	withLoggingContextKnobs(t, 0, nil)
	unset := logToolsSettingsFor(AIConfig{LogToolsMaxContext: -7, LogToolsDefaultContext: intPtr(-3)})
	assert.Equal(t, logToolsSettings{MaxTokens: 4000, MaxResults: 50, MaxContext: 50, DefaultContext: 10, Window: "1h"}, unset,
		"nothing set anywhere, hand-built negatives included: the built-ins")
}

// TestLoadConfigDirLogToolsContextKnobs loads the two context knobs from all
// three homes and pins the cascade end to end: [logging] in config.toml is
// the root, services.toml and chats.toml override it, and an explicit
// logtools_default_context = 0 is a value (off) at every level.
func TestLoadConfigDirLogToolsContextKnobs(t *testing.T) {
	dir := createTestConfigDir(t, `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"

[logging]
enabled = true
logtools_max_context = 30
logtools_default_context = 4
`, map[string]string{
		"services.toml": `
[svc]
baseurl = "http://localhost:1"
[logsvc]
baseurl = "http://localhost:2"
logtools_max_context = 20
logtools_default_context = 8
[offsvc]
baseurl = "http://localhost:3"
logtools_default_context = 0
`,
		"chats.toml": `
[plain]
service = "svc"
model = "m"
[inherit]
service = "logsvc"
model = "m"
[off]
service = "logsvc"
model = "m"
logtools_default_context = 0
[tight]
service = "svc"
model = "m"
logtools_max_context = 2
[svcoff]
service = "offsvc"
model = "m"
`,
	})
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	require.NotNil(t, cfg.Logging.LogToolsDefaultContext, "[logging] logtools_default_context decodes")
	assert.Equal(t, 30, cfg.Logging.LogToolsMaxContext, "[logging] logtools_max_context decodes")
	assert.Equal(t, 4, *cfg.Logging.LogToolsDefaultContext)
	require.NotNil(t, cfg.Services["logsvc"].LogToolsDefaultContext)
	assert.Equal(t, 8, *cfg.Services["logsvc"].LogToolsDefaultContext, "services.toml decodes")

	// The resolver reads the root arm from the live [logging]: install the
	// loaded values exactly as boot would.
	withLoggingContextKnobs(t, cfg.Logging.LogToolsMaxContext, cfg.Logging.LogToolsDefaultContext)
	tests := []struct {
		name                   string
		cmd                    AIConfig
		maxContext, defaultCtx int
		effective              int
	}{
		{"plain command on a plain service: the root", cfg.Commands.Chats["plain"], 30, 4, 4},
		{"service beats root", cfg.Commands.Chats["inherit"], 20, 8, 8},
		{"a command's explicit 0 beats the service", cfg.Commands.Chats["off"], 20, 0, 0},
		{"a service-wide 0 inherits as a value (off)", cfg.Commands.Chats["svcoff"], 30, 0, 0},
		{"a command cap below the root default caps the effective default", cfg.Commands.Chats["tight"], 2, 4, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := logToolsSettingsFor(tt.cmd)
			assert.Equal(t, tt.maxContext, s.MaxContext, "MaxContext")
			assert.Equal(t, tt.defaultCtx, s.DefaultContext, "DefaultContext")
			assert.Equal(t, tt.effective, s.EffectiveDefaultContext(), "EffectiveDefaultContext")
		})
	}
}

func TestLoadConfigDirLoggingContextKnobs(t *testing.T) {
	// A root default of 0 is a value (off), not an error.
	dir := createTestConfigDir(t, "[networks.testnet]\nnick = \"bot\"\n[[networks.testnet.servers]]\nhost = \"irc.example.com\"\n\n[logging]\nlogtools_default_context = 0\n", nil)
	defer os.RemoveAll(dir)
	cfg, err := loadConfigDir(dir)
	require.NoError(t, err, "an explicit 0 is not a load error: it turns the default off")
	require.NotNil(t, cfg.Logging.LogToolsDefaultContext)
	assert.Equal(t, 0, *cfg.Logging.LogToolsDefaultContext)

	cases := []struct{ name, logging, wantErr string }{
		{"negative cap", "[logging]\nlogtools_max_context = -1\n", "[logging]: logtools_max_context must be positive"},
		{"negative default", "[logging]\nlogtools_default_context = -2\n", "[logging]: logtools_default_context must be zero or positive"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := createTestConfigDir(t, "[networks.testnet]\nnick = \"bot\"\n[[networks.testnet.servers]]\nhost = \"irc.example.com\"\n\n"+tc.logging, nil)
			defer os.RemoveAll(dir)
			_, err := loadConfigDir(dir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestLoadConfigDirLogTools(t *testing.T) {
	dir := createTestConfigDir(t, `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`, map[string]string{
		"services.toml": `
[svc]
baseurl = "http://localhost:1"
logtools_max_tokens = 0
[logsvc]
baseurl = "http://localhost:2"
logtools = true
logtools_max_tokens = 2500
logtools_window = "2h"
`,
		"chats.toml": `
[plain]
service = "svc"
model = "m"
[own]
service = "svc"
model = "m"
logtools = true
logtools_max_results = 25
logtools_max_tokens = 0
[inherit]
service = "logsvc"
model = "m"
logtools_max_tokens = 0
`,
	})
	defer os.RemoveAll(dir)

	// This fixture opts commands in while logging is off, so loading it logs
	// the designed WARN — exactly one per opted-in command, pinned below
	// (the WARN's wording is pinned by TestLoadConfigDirLogToolsWarnsWhenLoggingDisabled).
	buf := captureCfgLogs(t)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err, "an explicit logtools_max_tokens = 0 is not a load error: a zero int means unset")
	assert.False(t, logToolsEnabled(cfg.Commands.Chats["plain"]), "unset command on a plain service stays off")
	own := logToolsSettingsFor(cfg.Commands.Chats["own"])
	assert.True(t, logToolsEnabled(cfg.Commands.Chats["own"]))
	assert.Equal(t, 25, own.MaxResults, "command-level cap")
	assert.Equal(t, 4000, own.MaxTokens, "an explicit 0 at the command AND the service loads and takes the default")
	inherited := logToolsSettingsFor(cfg.Commands.Chats["inherit"])
	assert.True(t, logToolsEnabled(cfg.Commands.Chats["inherit"]), "service-level logtools inherited")
	assert.Equal(t, 2500, inherited.MaxTokens, "a 0 at the command means UNSET: the service's value cascades through it (a zero that 'stuck' would be the 4000 default)")
	assert.Equal(t, "2h", inherited.Window)
	assert.Equal(t, []string{"commands.chats.inherit", "commands.chats.own"}, cfgLogWarnCommands(t, buf, logToolsDisabledWarn),
		"one WARN per opted-in command — set on the command OR inherited from its service — and none for the command that did not opt in")
}

func TestLoadConfigDirRejectsBadLogToolsKnobs(t *testing.T) {
	svc := func(extra string) string {
		return "[svc]\nbaseurl = \"http://localhost:1\"\n" + extra
	}
	chat := func(extra string) string {
		return "[c]\nservice = \"svc\"\nmodel = \"m\"\n" + extra
	}
	cases := []struct {
		name, service, chats, wantErr string
	}{
		{"negative tokens at command", svc(""), chat("logtools_max_tokens = -5\n"), "commands.chats.c logtools_max_tokens must be positive"},
		{"negative results at service", svc("logtools_max_results = -1\n"), chat(""), "services.svc logtools_max_results must be positive"},
		{"negative context at command", svc(""), chat("logtools_max_context = -2\n"), "commands.chats.c logtools_max_context must be positive"},
		{"negative default context at service", svc("logtools_default_context = -1\n"), chat(""), "services.svc logtools_default_context must be zero or positive"},
		{"negative default context at command", svc(""), chat("logtools_default_context = -4\n"), "commands.chats.c logtools_default_context must be zero or positive"},
		{"bad window at command", svc(""), chat("logtools_window = \"soon\"\n"), `commands.chats.c logtools_window "soon" is not a duration`},
		{"bad window at service", svc("logtools_window = \"12x\"\n"), chat(""), `services.svc logtools_window "12x" is not a duration`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := createTestConfigDir(t, `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`, map[string]string{"services.toml": tc.service, "chats.toml": tc.chats})
			defer os.RemoveAll(dir)
			_, err := loadConfigDir(dir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// logToolsDisabledWarn is the start of the message validateAIConfig logs for
// a command that is opted into the log tools while [logging] is disabled.
const logToolsDisabledWarn = "logtools is set but [logging] is disabled"

// captureCfgLogs swaps loggerCfg for a JSON-formatted buffer logger for the
// test, restoring after. The JSON formatter is pinned explicitly via
// NewLogger3 so the line shape does not depend on logxi's TTY detection.
// Not safe under t.Parallel (package-level swap).
func captureCfgLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := loggerCfg
	loggerCfg = logxi.NewLogger3(logxi.NewConcurrentWriter(&buf), "config", logxi.NewJSONFormatter("config"))
	loggerCfg.SetLevel(logxi.LevelAll)
	t.Cleanup(func() { loggerCfg = old })
	return &buf
}

// cfgLogWarnCommands returns the "command" key of every captured WRN line
// whose message begins with msg, sorted (commands are validated in map
// order).
func cfgLogWarnCommands(t *testing.T, buf *bytes.Buffer, msg string) []string {
	t.Helper()
	var cmds []string
	for _, line := range strings.Split(buf.String(), "\n") {
		var rec struct {
			Level   string `json:"_l"`
			Message string `json:"_m"`
			Command string `json:"command"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue // blank, or not a logger line
		}
		if rec.Level == "WRN" && strings.HasPrefix(rec.Message, msg) {
			cmds = append(cmds, rec.Command)
		}
	}
	sort.Strings(cmds)
	return cmds
}

func TestLoadConfigDirLogToolsWarnsWhenLoggingDisabled(t *testing.T) {
	// No [logging] block: logging is disabled.
	dir := createTestConfigDir(t, `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`, map[string]string{
		"services.toml": `
[svc]
baseurl = "http://localhost:1"
[logsvc]
baseurl = "http://localhost:2"
logtools = true
`,
		"chats.toml": `
[plain]
service = "svc"
model = "m"
[own]
service = "svc"
model = "m"
logtools = true
[inherit]
service = "logsvc"
model = "m"
[off]
service = "logsvc"
model = "m"
logtools = false
`,
	})
	defer os.RemoveAll(dir)

	buf := captureCfgLogs(t)
	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	// Warned, not rejected: the tools stay configured but are never offered.
	assert.True(t, logToolsEnabled(cfg.Commands.Chats["inherit"]))
	assert.ElementsMatch(t, []string{"commands.chats.own", "commands.chats.inherit"}, cfgLogWarnCommands(t, buf, logToolsDisabledWarn),
		"one WARN per opted-in command — set on the command OR inherited from its service; none for plain, none for an explicit false")
}

func TestLogToolsLoggingMismatchOnLoadAndReload(t *testing.T) {
	// /reload re-validates every command against a temporary Config; it must
	// judge the mismatch against the boot-time [logging] value ([logging] is
	// not reloadable), exactly as the boot load does. One command opts in
	// itself, one inherits the opt-in from its service.
	servicesTOML := `
[svc]
baseurl = "http://localhost:1"
[logsvc]
baseurl = "http://localhost:2"
logtools = true
`
	chatsTOML := `
[own]
service = "svc"
model = "m"
logtools = true
[inherit]
service = "logsvc"
model = "m"
`
	tests := []struct {
		name     string
		logging  string // the [logging] block of config.toml
		wantWarn bool
	}{
		{"logging enabled: silent at boot and on reload", "[logging]\nenabled = true\n", false},
		{"logging disabled: WARN at boot and on reload", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := createTestConfigDir(t, tt.logging+`
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`, map[string]string{
				"services.toml": servicesTOML,
				"chats.toml":    chatsTOML,
			})
			defer os.RemoveAll(dir)

			var want []string
			if tt.wantWarn {
				want = []string{"commands.chats.inherit", "commands.chats.own"}
			}
			buf := captureCfgLogs(t)
			cfg, err := loadConfigDir(dir)
			require.NoError(t, err)
			assert.Equal(t, want, cfgLogWarnCommands(t, buf, logToolsDisabledWarn), "boot")
			buf.Reset()
			require.NoError(t, loadReloadableDir(dir, &cfg))
			assert.Equal(t, want, cfgLogWarnCommands(t, buf, logToolsDisabledWarn), "reload")
		})
	}
}

func TestAIConfigApplyDefaults_LogToolsHandBuiltNegatives(t *testing.T) {
	// The loader rejects negatives before ApplyDefaults ever runs
	// (validateLogToolsKnobs precedes its one production call site), so this
	// pins the defensive contract for hand-built configs: a non-positive
	// value reads as unset at either level. For the tokens, results and
	// window knobs "unset" takes the built-in right here; for the two
	// CONTEXT knobs ApplyDefaults emits UNSET (0 / nil) instead — never a
	// negative — so the resolver can still apply the root [logging] arm
	// before the built-in, and it guards on its own for configs that skipped
	// ApplyDefaults.
	svcNegative := Service{LogToolsMaxTokens: -7, LogToolsMaxResults: -1, LogToolsMaxContext: -3, LogToolsDefaultContext: intPtr(-2)}
	cmdNegative := AIConfig{LogToolsMaxTokens: -9, LogToolsMaxResults: -2, LogToolsMaxContext: -4, LogToolsDefaultContext: intPtr(-5)}
	for _, tt := range []struct {
		name string
		cfg  AIConfig
		svc  Service
	}{
		{"negative on the command", cmdNegative, Service{}},
		{"negative on the service, command unset", AIConfig{}, svcNegative},
		{"negative on both", cmdNegative, svcNegative},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.ApplyDefaults(tt.svc)
			assert.Equal(t, 4000, cfg.LogToolsMaxTokens, "LogToolsMaxTokens")
			assert.Equal(t, 50, cfg.LogToolsMaxResults, "LogToolsMaxResults")
			assert.Equal(t, "1h", cfg.LogToolsWindow, "LogToolsWindow")
			assert.Equal(t, 0, cfg.LogToolsMaxContext, "LogToolsMaxContext: 0 = unset — never a negative")
			assert.Nil(t, cfg.LogToolsDefaultContext, "LogToolsDefaultContext: nil = unset — a negative reads as unset at either level")
		})
	}
	withLoggingContextKnobs(t, 0, nil)
	assert.Equal(t, logToolsSettings{MaxTokens: 4000, MaxResults: 50, MaxContext: 50, DefaultContext: 10, Window: "1h"},
		logToolsSettingsFor(AIConfig{LogTools: boolPtr(true), LogToolsMaxTokens: -5, LogToolsMaxResults: -6, LogToolsMaxContext: -7, LogToolsDefaultContext: intPtr(-5)}),
		"the resolver's own guard, for configs that skipped ApplyDefaults")
}
