package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/web-casa/divemakeup/internal/config"
	"github.com/web-casa/divemakeup/internal/decision"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/engine/classic"
	"github.com/web-casa/divemakeup/internal/ipc"
)

func TestResolveClassicPlannerFromPersistedL3PlannerConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	store, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	cfg := config.DefaultConfig()
	cfg.Planner.Enabled = true
	cfg.Planner.Protocol = config.CustomProtocolOpenAI
	cfg.Planner.BaseURL = "https://api.deepseek.com/v1"
	cfg.Planner.Model = "deepseek-v4-pro"
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	secrets := config.NewMemorySecretStore()
	if err := secrets.Set(config.SecretKeyPlannerAPIKey, []byte("sk-deepseek-planner-key")); err != nil {
		t.Fatalf("Set planner key: %v", err)
	}

	res, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{
		ConfigPath: cfgPath,
		Secrets:    secrets,
	})
	if err != nil {
		t.Fatalf("resolveClassicPlannerSettings: %v", err)
	}
	defer config.ZeroBytes(res.APIKey)

	if res.Source != "config.planner" {
		t.Fatalf("expected source config.planner, got %q", res.Source)
	}
	if res.Endpoint != "https://api.deepseek.com/v1/chat/completions" {
		t.Fatalf("expected normalized /chat/completions endpoint, got %q", res.Endpoint)
	}
	if res.Model != "deepseek-v4-pro" || string(res.APIKey) != "sk-deepseek-planner-key" {
		t.Fatalf("unexpected planner resolution: model=%q keyLen=%d", res.Model, len(res.APIKey))
	}
}

func TestResolveClassicPlannerReusesCustomPrimaryWhenDisabled(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	store, _ := config.NewStore(cfgPath)
	cfg := config.DefaultConfig()
	cfg.Planner.Enabled = false
	cfg.Provider.Active = config.ProviderCustom
	cfg.Provider.CustomProtocol = config.CustomProtocolAnthropic
	cfg.Provider.CustomBaseURL = "https://api.anthropic.com/v1"
	cfg.Provider.CustomModel = "claude-sonnet-5-5"
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	secrets := config.NewMemorySecretStore()
	_ = secrets.Set(config.SecretKeyCustomAPIKey, []byte("sk-ant-primary"))

	res, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{
		ConfigPath: cfgPath,
		Secrets:    secrets,
	})
	if err != nil {
		t.Fatalf("resolveClassicPlannerSettings fallback: %v", err)
	}
	defer config.ZeroBytes(res.APIKey)

	if res.Source != "config.provider.custom" || res.Protocol != config.CustomProtocolAnthropic {
		t.Fatalf("expected custom primary fallback, got source=%q proto=%q", res.Source, res.Protocol)
	}
	if res.Endpoint != "https://api.anthropic.com/v1/messages" {
		t.Fatalf("expected /messages endpoint, got %q", res.Endpoint)
	}
	if string(res.APIKey) != "sk-ant-primary" {
		t.Fatal("expected custom primary API key from keychain")
	}
}

func TestResolveClassicPlannerLoopbackAllowsEmptyKeyAndRemoteFailsClosed(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	store, _ := config.NewStore(cfgPath)

	// 1. Loopback Ollama with empty key MUST succeed.
	cfg := config.DefaultConfig()
	cfg.Planner.Enabled = true
	cfg.Planner.BaseURL = "http://127.0.0.1:11434/v1"
	cfg.Planner.Model = "qwen2.5:14b"
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save loopback: %v", err)
	}
	res, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{
		ConfigPath: cfgPath,
		Secrets:    config.NewMemorySecretStore(),
	})
	if err != nil {
		t.Fatalf("loopback empty key should succeed: %v", err)
	}
	if len(res.APIKey) != 0 || res.Endpoint != "http://127.0.0.1:11434/v1/chat/completions" {
		t.Fatalf("unexpected loopback resolution: %+v", res)
	}

	// 2. Remote HTTPS without key MUST fail closed.
	cfg.Planner.BaseURL = "https://api.openai.com/v1"
	cfg.Planner.Model = "gpt-5.4"
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save remote: %v", err)
	}
	if _, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{
		ConfigPath: cfgPath,
		Secrets:    config.NewMemorySecretStore(),
	}); err == nil || !strings.Contains(err.Error(), "API key missing") {
		t.Fatalf("expected missing API key error for remote planner, got %v", err)
	}

	// 3. P2-3: Loopback Anthropic planner with empty key MUST succeed in both resolver and constructor.
	cfg.Planner.Enabled = true
	cfg.Planner.Protocol = config.CustomProtocolAnthropic
	cfg.Planner.BaseURL = "http://127.0.0.1:8080/v1"
	cfg.Planner.Model = "claude-local-proxy"
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save loopback anthropic: %v", err)
	}
	antRes, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{
		ConfigPath: cfgPath,
		Secrets:    config.NewMemorySecretStore(),
	})
	if err != nil {
		t.Fatalf("P2-3: loopback anthropic resolver failed: %v", err)
	}
	ap, err := classic.NewAnthropicCompatPlanner(classic.AnthropicCompatConfig{
		Endpoint:    antRes.Endpoint,
		Model:       antRes.Model,
		APIKeyBytes: antRes.APIKey,
	})
	if err != nil {
		t.Fatalf("P2-3: NewAnthropicCompatPlanner must allow empty key on loopback: %v", err)
	}
	ap.Close()

	// 4. P2-4: Explicit missing OR corrupt -config file MUST fail closed (never silently fallback).
	if _, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{
		ConfigPath:   filepath.Join(dir, "does-not-exist.json"),
		FlagEndpoint: "http://127.0.0.1:11434/v1",
		FlagModel:    "llama3",
	}); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("P2-4: expected fail-closed error for missing explicit -config, got %v", err)
	}
	corruptPath := filepath.Join(dir, "corrupt.json")
	_ = os.WriteFile(corruptPath, []byte(`{not valid json`), 0o600)
	if _, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{
		ConfigPath:   corruptPath,
		FlagEndpoint: "http://127.0.0.1:11434/v1",
		FlagModel:    "llama3",
	}); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("P2-4: expected fail-closed error for corrupt -config, got %v", err)
	}
}

func TestBuildRuntimeVLMGrounderWiringAndLocalAuth(t *testing.T) {
	// 1. Disabled or ax_only MUST return nil VLMResolver (zero image uploads).
	if got := buildRuntimeVLMGrounder(config.GroundingConfig{Enabled: false, Mode: config.GroundingModeVLMOnly}, config.NewMemorySecretStore()); got != nil {
		t.Fatalf("disabled grounding must return nil resolver")
	}
	if got := buildRuntimeVLMGrounder(config.GroundingConfig{Enabled: true, Mode: config.GroundingModeAXOnly}, config.NewMemorySecretStore()); got != nil {
		t.Fatalf("ax_only grounding must return nil resolver")
	}

	// 2. Enabled grounding wires SecretKeyGroundingAPIKey (and managed local token override on matching loopback port).
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": `{"found":true,"x":500,"y":500,"confidence":0.9}`}},
			},
		})
	}))
	defer srv.Close()

	var jpegBuf bytes.Buffer
	_ = jpeg.Encode(&jpegBuf, image.NewRGBA(image.Rect(0, 0, 1000, 500)), nil)

	secrets := config.NewMemorySecretStore()
	_ = secrets.Set(config.SecretKeyGroundingAPIKey, []byte("sk-ground-dedicated"))

	res := buildRuntimeVLMGrounder(config.GroundingConfig{
		Enabled: true,
		Mode:    config.GroundingModeAXThenVLM,
		BaseURL: srv.URL + "/v1",
		Model:   "Qwen/Qwen2.5-VL-7B-Instruct",
	}, secrets)
	if res == nil {
		t.Fatal("expected non-nil VLMResolver when grounding is enabled")
	}
	// 2. Enabled grounding on loopback MUST NOT leak cloud SecretKeyGroundingAPIKey (strict loopback isolation),
	// while still succeeding unauthenticated against local servers.
	pt, conf, err := res.Resolve(context.Background(), "Save button", jpegBuf.Bytes())
	if err != nil || pt.X != 500 || pt.Y != 250 || conf != 0.9 || gotAuth != "" {
		t.Fatalf("unexpected loopback grounding resolve (cloud key must NOT be sent to loopback): pt=%+v conf=%.2f auth=%q err=%v", pt, conf, gotAuth, err)
	}

	// 3. When a managed local token file matches the loopback port, it takes precedence over stale keys.
	parts := strings.Split(srv.Listener.Addr().String(), ":")
	port, _ := strconv.Atoi(parts[len(parts)-1])
	tokPath := filepath.Join(t.TempDir(), "runtime.token")
	if err := config.WriteManagedLocalTokenFile(tokPath, port, "dive-local-ephemeral-999"); err != nil {
		t.Fatalf("WriteManagedLocalTokenFile: %v", err)
	}
	t.Setenv(config.LocalLLMTokenFileEnv, tokPath)
	pt, _, err = res.Resolve(context.Background(), "Save button", jpegBuf.Bytes())
	if err != nil || pt.X != 500 || gotAuth != "Bearer dive-local-ephemeral-999" {
		t.Fatalf("expected managed local token precedence on matching port, auth=%q err=%v", gotAuth, err)
	}

	// 4. Grounding Protocol=openai_responses wires /v1/responses cleanly (Codex A P2-4, Pi A P1-2).
	var respPath string
	respSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		respPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"{\"found\":true,\"x\":250,\"y\":500,\"confidence\":0.91}"}]}]}`))
	}))
	defer respSrv.Close()
	respRes := buildRuntimeVLMGrounderWithLocal(config.GroundingConfig{
		Enabled:  true,
		Mode:     config.GroundingModeVLMOnly,
		Protocol: config.CustomProtocolOpenAIResponses,
		BaseURL:  respSrv.URL + "/v1",
		Model:    "gpt-6.2-sol",
	}, config.LocalLLMConfig{}, config.NewMemorySecretStore())
	if respRes == nil {
		t.Fatal("expected non-nil VLMResolver for openai_responses protocol")
	}
	pt2, _, err := respRes.Resolve(context.Background(), "Cancel", jpegBuf.Bytes())
	if err != nil || respPath != "/v1/responses" || pt2.X != 250 || pt2.Y != 250 {
		t.Fatalf("openai_responses grounding resolve: path=%q pt=%+v err=%v", respPath, pt2, err)
	}
}

func TestV053PlannerSendImageOriginBinding(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Planner.Enabled = true
	cfg.Planner.BaseURL = "http://127.0.0.1:11434/v1"
	cfg.Planner.SendImage = true

	if !shouldSendPlannerImages(cfg, resolvedClassicPlanner{Source: "config.planner", Endpoint: "http://127.0.0.1:11434/v1/chat/completions"}, "vlm_only") {
		t.Fatal("expected SendImage=true for persisted config.planner")
	}
	if shouldSendPlannerImages(cfg, resolvedClassicPlanner{Source: "config.planner", Endpoint: "http://127.0.0.1:11434/v1/chat/completions"}, string(config.GroundingModeAXOnly)) {
		t.Fatal("ax_only mode must ALWAYS disable planner screenshot uploads")
	}
	if shouldSendPlannerImages(cfg, resolvedClassicPlanner{Source: "cli", Endpoint: "https://other.example.com/v1/chat/completions"}, "vlm_only") {
		t.Fatal("CLI override to different host MUST NOT inherit persisted Planner.SendImage=true")
	}
	if !shouldSendPlannerImages(cfg, resolvedClassicPlanner{Source: "cli", Endpoint: "http://127.0.0.1:11434/v1/responses"}, "vlm_only") {
		t.Fatal("same-origin CLI override should preserve explicit Planner.SendImage=true")
	}
}

func TestAllowLANPlaintextHTTPPropagationAcrossRuntimeAndCore(t *testing.T) {
	const lanBase = "http://192.168.1.50:11434/v1"
	const lanChat = lanBase + "/chat/completions"
	const lanResp = lanBase + "/responses"
	const lanMsgs = lanBase + "/messages"

	// 1. decision.ValidateDecisionEndpointWithPolicy & engines
	if _, err := decision.ValidateDecisionEndpointWithPolicy(lanBase, false); err == nil {
		t.Fatal("expected LAN HTTP rejected when allowLAN=false")
	}
	if got, err := decision.ValidateDecisionEndpointWithPolicy(lanBase, true); err != nil || got != lanBase {
		t.Fatalf("expected LAN HTTP accepted when allowLAN=true, got=%q err=%v", got, err)
	}
	if _, err := decision.NewStructuredDecisionEngine(decision.StructuredDecisionOptions{
		Endpoint: lanChat,
		Secret:   decision.StaticSecret([]byte("sk-lan")),
	}); err == nil {
		t.Fatal("StructuredDecisionEngine must reject LAN HTTP when AllowLANPlaintextHTTP=false")
	}
	if _, err := decision.NewStructuredDecisionEngine(decision.StructuredDecisionOptions{
		Endpoint:              lanChat,
		AllowLANPlaintextHTTP: true,
		Secret:                decision.StaticSecret([]byte("sk-lan")),
	}); err != nil {
		t.Fatalf("StructuredDecisionEngine must allow LAN HTTP when AllowLANPlaintextHTTP=true: %v", err)
	}
	if _, err := decision.NewOpenAIDecisionEngine(decision.OpenAIDecisionOptions{
		Name:    "openai_decisions",
		BaseURL: lanBase,
		Model:   "gpt-6-luna",
	}); err == nil {
		t.Fatal("OpenAIDecisionEngine must reject LAN HTTP when AllowLANPlaintextHTTP=false")
	}
	if _, err := decision.NewOpenAIDecisionEngine(decision.OpenAIDecisionOptions{
		Name:                  "openai_decisions",
		BaseURL:               lanBase,
		AllowLANPlaintextHTTP: true,
		Model:                 "gpt-6-luna",
	}); err != nil {
		t.Fatalf("OpenAIDecisionEngine must allow LAN HTTP when AllowLANPlaintextHTTP=true: %v", err)
	}

	// 2. classic planners (OpenAI-compat, Responses, Anthropic-compat)
	if _, err := classic.NewOpenAICompatPlanner(classic.OpenAICompatConfig{Endpoint: lanChat, Model: "m"}); err == nil {
		t.Fatal("NewOpenAICompatPlanner must reject LAN HTTP by default")
	}
	if p, err := classic.NewOpenAICompatPlanner(classic.OpenAICompatConfig{Endpoint: lanChat, AllowLANPlaintextHTTP: true, Model: "m"}); err != nil {
		t.Fatalf("NewOpenAICompatPlanner with AllowLANPlaintextHTTP=true failed: %v", err)
	} else {
		p.Close()
	}
	if _, err := classic.NewOpenAIResponsesPlanner(classic.OpenAICompatConfig{Endpoint: lanResp, Model: "m"}); err == nil {
		t.Fatal("NewOpenAIResponsesPlanner must reject LAN HTTP by default")
	}
	if p, err := classic.NewOpenAIResponsesPlanner(classic.OpenAICompatConfig{Endpoint: lanResp, AllowLANPlaintextHTTP: true, Model: "m"}); err != nil {
		t.Fatalf("NewOpenAIResponsesPlanner with AllowLANPlaintextHTTP=true failed: %v", err)
	} else {
		p.Close()
	}
	if _, err := classic.NewAnthropicCompatPlanner(classic.AnthropicCompatConfig{Endpoint: lanMsgs, Model: "m", APIKey: "sk-lan"}); err == nil {
		t.Fatal("NewAnthropicCompatPlanner must reject LAN HTTP by default")
	}
	if p, err := classic.NewAnthropicCompatPlanner(classic.AnthropicCompatConfig{Endpoint: lanMsgs, AllowLANPlaintextHTTP: true, Model: "m", APIKey: "sk-lan"}); err != nil {
		t.Fatalf("NewAnthropicCompatPlanner with AllowLANPlaintextHTTP=true failed: %v", err)
	} else {
		p.Close()
	}

	// 3. buildRuntimeDecisionRouterWithPolicy propagates allowLAN & logs init error when disallowed.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	decCfg := config.DecisionConfig{
		Strategy:        config.DecisionStrategyHybrid,
		Backend:         config.DecisionBackendStructured,
		StructuredURL:   lanBase,
		StructuredModel: "local-decider",
	}
	secrets := config.NewMemorySecretStore()
	_ = secrets.Set(config.SecretKeyDecisionCustomAPIKey, []byte("sk-lan"))
	_ = buildRuntimeDecisionRouterWithPolicy(decCfg, config.LocalLLMConfig{}, secrets, false, logger)
	if !strings.Contains(logBuf.String(), "init failed") {
		t.Fatalf("expected warning log when LAN decision router rejected with allowLAN=false, got: %s", logBuf.String())
	}
	logBuf.Reset()
	_ = buildRuntimeDecisionRouterWithPolicy(decCfg, config.LocalLLMConfig{}, secrets, true, logger)
	if strings.Contains(logBuf.String(), "init failed") {
		t.Fatalf("expected no init error when LAN decision router opted in, got: %s", logBuf.String())
	}

	// 4. buildRuntimeVLMGrounderWithPolicy propagates allowLAN & logs error instead of failing silently.
	gCfg := config.GroundingConfig{
		Enabled: true,
		Mode:    config.GroundingModeVLMOnly,
		BaseURL: lanBase,
		Model:   "qwen3-vl:4b",
	}
	logBuf.Reset()
	if got := buildRuntimeVLMGrounderWithPolicy(gCfg, config.LocalLLMConfig{}, secrets, false, logger); got != nil {
		t.Fatal("expected nil VLMResolver when allowLAN=false on LAN HTTP URL")
	}
	if !strings.Contains(logBuf.String(), "init failed") {
		t.Fatalf("expected warning log when VLM grounder build fails, got: %s", logBuf.String())
	}
	logBuf.Reset()
	if got := buildRuntimeVLMGrounderWithPolicy(gCfg, config.LocalLLMConfig{}, secrets, true, logger); got == nil {
		t.Fatalf("expected non-nil VLMResolver when allowLAN=true on LAN HTTP URL, log=%s", logBuf.String())
	}
}

func TestResolveClassicPlannerCLIBridgeModel(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	store, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// 1. Empty CLIBridgeModel MUST stay empty so CLI uses its own default,
	//    NEVER inheriting the HTTP cfg.Planner.Model.
	cfg := config.DefaultConfig()
	cfg.Planner.Enabled = true
	cfg.Planner.BaseURL = "https://api.deepseek.com/v1"
	cfg.Planner.Model = "deepseek-v4-pro"
	cfg.Planner.CLIBridge = config.CLIBridgeCodex
	cfg.Planner.CLIBridgeModel = ""
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save default cli bridge model: %v", err)
	}
	res, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{
		ConfigPath: cfgPath,
		Secrets:    config.NewMemorySecretStore(),
	})
	if err != nil {
		t.Fatalf("resolveClassicPlannerSettings (empty cli_bridge_model): %v", err)
	}
	if res.Source != "cli_bridge" || res.CLIBridge != "codex" || res.Model != "" {
		t.Fatalf("expected cli_bridge codex with empty default model, got source=%q bridge=%q model=%q", res.Source, res.CLIBridge, res.Model)
	}

	// 2. Explicit valid CLIBridgeModel is trimmed and forwarded accurately.
	cfg.Planner.CLIBridgeModel = "  gpt-5-codex  "
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save explicit cli bridge model: %v", err)
	}
	res, _, err = resolveClassicPlannerSettings(classicPlannerResolveOpts{
		ConfigPath: cfgPath,
		Secrets:    config.NewMemorySecretStore(),
	})
	if err != nil {
		t.Fatalf("resolveClassicPlannerSettings (explicit cli_bridge_model): %v", err)
	}
	if res.Source != "cli_bridge" || res.CLIBridge != "codex" || res.Model != "gpt-5-codex" {
		t.Fatalf("expected cli_bridge codex with model gpt-5-codex, got source=%q bridge=%q model=%q", res.Source, res.CLIBridge, res.Model)
	}

	// 3. Invalid leading '-' flag injection in raw config.json MUST fail closed.
	badCfgPath := filepath.Join(dir, "bad_cli_model.json")
	rawJSON := []byte(`{"planner":{"cli_bridge":"codex","cli_bridge_model":"--danger-exec"}}`)
	if err := os.WriteFile(badCfgPath, rawJSON, 0o600); err != nil {
		t.Fatalf("WriteFile bad config: %v", err)
	}
	if _, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{
		ConfigPath: badCfgPath,
		Secrets:    config.NewMemorySecretStore(),
	}); err == nil {
		t.Fatal("expected fail-closed error when cli_bridge_model starts with '-'")
	}

	// 4. Non-CLI HTTP planner path remains unchanged (still uses cfg.Planner.Model).
	cfg.Planner.CLIBridge = config.CLIBridgeNone
	cfg.Planner.CLIBridgeModel = "gpt-5-codex"
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save non-cli planner: %v", err)
	}
	secrets := config.NewMemorySecretStore()
	_ = secrets.Set(config.SecretKeyPlannerAPIKey, []byte("sk-deepseek-key"))
	res, _, err = resolveClassicPlannerSettings(classicPlannerResolveOpts{
		ConfigPath: cfgPath,
		Secrets:    secrets,
	})
	if err != nil {
		t.Fatalf("resolveClassicPlannerSettings (non-cli): %v", err)
	}
	defer config.ZeroBytes(res.APIKey)
	if res.Source != "config.planner" || res.Model != "deepseek-v4-pro" {
		t.Fatalf("non-cli path should preserve Planner.Model, got source=%q model=%q", res.Source, res.Model)
	}

	// 5. Switching from CLI bridge back to a cloud platform via BuildPlatformConfigPatch MUST clear
	// stale CLIBridge/CLIBridgeModel so resolveClassicPlannerSettings routes to the new cloud platform.
	cliCfg := config.DefaultConfig()
	cliCfg.Planner.CLIBridge = config.CLIBridgeClaude
	cliCfg.Planner.CLIBridgeModel = "claude-sonnet-4-5"
	cloudCfg, _, pErr := config.BuildPlatformConfigPatch(cliCfg, config.PlatformDeepSeek, "", "", "")
	if pErr != nil {
		t.Fatalf("BuildPlatformConfigPatch(DeepSeek): %v", pErr)
	}
	if err := store.Save(cloudCfg); err != nil {
		t.Fatalf("Save patched cloud config: %v", err)
	}
	cloudSecrets := config.NewMemorySecretStore()
	_ = cloudSecrets.Set(config.SecretKeyDeepSeekAPIKey, []byte("sk-deepseek-switched"))
	res, _, err = resolveClassicPlannerSettings(classicPlannerResolveOpts{
		ConfigPath: cfgPath,
		Secrets:    cloudSecrets,
	})
	if err != nil {
		t.Fatalf("resolveClassicPlannerSettings after CLI->cloud switch: %v", err)
	}
	defer config.ZeroBytes(res.APIKey)
	if res.Source != "config.planner" || res.CLIBridge != "" || res.Model != "deepseek-v4-pro" {
		t.Fatalf("CLI->cloud switch should route to cloud planner, got %+v", res)
	}
}

func TestV075VendorFallbackResolutionAndImageConsent(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	store, _ := config.NewStore(cfgPath)

	// 1. Qwen CN & Intl use DashScope OpenAI-compat and SecretKeyQwenAPIKey (never SecretKeyPlannerAPIKey).
	for _, tc := range []struct {
		region config.QwenRegion
		wantEP string
	}{
		{config.QwenRegionCN, "https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions"},
		{config.QwenRegionIntl, "https://dashscope-intl.aliyuncs.com/compatible-mode/v1/chat/completions"},
	} {
		cfg := config.DefaultConfig()
		cfg.Planner.Enabled = false
		cfg.Provider.Active = config.ProviderQwen
		cfg.Provider.QwenRegion = tc.region
		if err := store.Save(cfg); err != nil {
			t.Fatalf("save qwen %s: %v", tc.region, err)
		}
		sec := config.NewMemorySecretStore()
		_ = sec.Set(config.SecretKeyPlannerAPIKey, []byte("sk-wrong-planner-key"))
		_ = sec.Set(config.SecretKeyQwenAPIKey, []byte("sk-qwen-real"))
		res, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{ConfigPath: cfgPath, Secrets: sec})
		if err != nil {
			t.Fatalf("qwen %s resolve failed: %v", tc.region, err)
		}
		if res.Source != "vendor_fallback" || res.Endpoint != tc.wantEP || res.Model != "qwen3.5-plus" || string(res.APIKey) != "sk-qwen-real" {
			t.Fatalf("unexpected qwen %s fallback: source=%q ep=%q model=%q key=%q", tc.region, res.Source, res.Endpoint, res.Model, string(res.APIKey))
		}
		config.ZeroBytes(res.APIKey)
	}

	// Qwen US has no verified host in PlatformBailian.OfficialHosts -> fail closed.
	cfgUS := config.DefaultConfig()
	cfgUS.Planner.Enabled = false
	cfgUS.Provider.Active = config.ProviderQwen
	cfgUS.Provider.QwenRegion = config.QwenRegionUS
	cfgUS.Provider.QwenModel = "qwen3.5-omni-flash-realtime"
	if err := store.Save(cfgUS); err != nil {
		t.Fatalf("save qwen us: %v", err)
	}
	if _, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{ConfigPath: cfgPath, Secrets: config.NewMemorySecretStore()}); err == nil {
		t.Fatal("expected QwenRegionUS vendor fallback to fail closed")
	}

	// 2. OpenAI & Gemini vendor fallback + planner key isolation.
	for _, tc := range []struct {
		provider  config.ProviderID
		slot      config.SecretKey
		wantEP    string
		wantModel string
	}{
		{config.ProviderOpenAI, config.SecretKeyOpenAIAPIKey, "https://api.openai.com/v1/chat/completions", "gpt-4o"},
		{config.ProviderGemini, config.SecretKeyGeminiAPIKey, "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions", "gemini-2.5-flash"},
	} {
		cfg := config.DefaultConfig()
		cfg.Planner.Enabled = false
		cfg.Provider.Active = tc.provider
		if err := store.Save(cfg); err != nil {
			t.Fatalf("save %s: %v", tc.provider, err)
		}
		// Only SecretKeyPlannerAPIKey present -> MUST NOT be sent to vendor fallback origin!
		secOnlyPlanner := config.NewMemorySecretStore()
		_ = secOnlyPlanner.Set(config.SecretKeyPlannerAPIKey, []byte("sk-planner-only"))
		if _, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{ConfigPath: cfgPath, Secrets: secOnlyPlanner}); err == nil {
			t.Fatalf("%s vendor fallback must NOT leak SecretKeyPlannerAPIKey", tc.provider)
		}
		sec := config.NewMemorySecretStore()
		_ = sec.Set(tc.slot, []byte("sk-vendor-ok"))
		res, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{ConfigPath: cfgPath, Secrets: sec})
		if err != nil {
			t.Fatalf("%s vendor fallback failed: %v", tc.provider, err)
		}
		if res.Source != "vendor_fallback" || res.Endpoint != tc.wantEP || res.Model != tc.wantModel || string(res.APIKey) != "sk-vendor-ok" {
			t.Fatalf("unexpected %s fallback: %+v", tc.provider, res)
		}
		config.ZeroBytes(res.APIKey)
	}

	// 3. Doubao fails closed cleanly without reusing Doubao Voice key on Ark.
	cfgDoubao := config.DefaultConfig()
	cfgDoubao.Planner.Enabled = false
	cfgDoubao.Provider.Active = config.ProviderDoubao
	if err := store.Save(cfgDoubao); err != nil {
		t.Fatalf("save doubao: %v", err)
	}
	secDoubao := config.NewMemorySecretStore()
	_ = secDoubao.Set(config.SecretKeyDoubaoAPIKey, []byte("sk-doubao-voice"))
	if _, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{ConfigPath: cfgPath, Secrets: secDoubao}); err == nil {
		t.Fatal("expected Doubao vendor fallback to fail closed")
	}

	// 4. Unknown provider "local" fails validation; real ProviderCustom + loopback uses ResolveLocalTokenForURL and ignores cloud keys.
	localCfgPath := filepath.Join(dir, "local_config.json")
	rawLocal := []byte(`{"provider":{"active":"local"},"planner":{"enabled":false},"local_llm":{"runtime_mode":"ollama","ollama_base_url":"http://127.0.0.1:11434/v1","ollama_model":"qwen2.5vl:7b"}}`)
	if err := os.WriteFile(localCfgPath, rawLocal, 0o600); err != nil {
		t.Fatalf("write local config: %v", err)
	}
	if _, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{ConfigPath: localCfgPath, Secrets: config.NewMemorySecretStore()}); err == nil {
		t.Fatal("expected unknown provider \"local\" to fail config validation")
	}
	customLoopCfg := config.DefaultConfig()
	customLoopCfg.Planner.Enabled = false
	customLoopCfg.Provider.Active = config.ProviderCustom
	customLoopCfg.Provider.CustomProtocol = config.CustomProtocolOpenAI
	customLoopCfg.Provider.CustomBaseURL = "http://127.0.0.1:11434/v1"
	customLoopCfg.Provider.CustomModel = "qwen2.5vl:7b"
	if err := store.Save(customLoopCfg); err != nil {
		t.Fatalf("save custom loopback config: %v", err)
	}
	loopSec := config.NewMemorySecretStore()
	_ = loopSec.Set(config.SecretKeyCustomAPIKey, []byte("sk-cloud-must-not-leak"))
	loopResParsed, _, err := resolveClassicPlannerSettings(classicPlannerResolveOpts{ConfigPath: cfgPath, Secrets: loopSec})
	if err != nil {
		t.Fatalf("ProviderCustom loopback resolution failed: %v", err)
	}
	if loopResParsed.Source != "config.provider.custom" || len(loopResParsed.APIKey) != 0 || loopResParsed.Endpoint != "http://127.0.0.1:11434/v1/chat/completions" {
		t.Fatalf("unexpected custom loopback resolution: source=%q ep=%q keyLen=%d", loopResParsed.Source, loopResParsed.Endpoint, len(loopResParsed.APIKey))
	}

	// 5. shouldSendPlannerImages policy for vendor_fallback & config.provider.custom (v0.7.6:
	// auto-send screenshots in execution mode without extra Planner.SendImage toggle when on
	// loopback or when capability-scoped "<provider>:screen" consent is granted; never accept legacy
	// unscoped provider IDs and never bypass ax_only).
	imgCfg := config.DefaultConfig()
	imgCfg.Provider.Active = config.ProviderOpenAI
	cloudRes := resolvedClassicPlanner{Source: "vendor_fallback", Endpoint: "https://api.openai.com/v1/chat/completions"}
	loopRes := resolvedClassicPlanner{Source: "vendor_fallback", Endpoint: "http://127.0.0.1:11434/v1/chat/completions"}

	if shouldSendPlannerImages(imgCfg, cloudRes, "vlm_only") {
		t.Fatal("vendor_fallback cloud MUST NOT upload images without capability-scoped consent")
	}
	if !shouldSendPlannerImages(imgCfg, loopRes, "vlm_only") {
		t.Fatal("vendor_fallback loopback should automatically allow images when grounding != ax_only")
	}
	if shouldSendPlannerImages(imgCfg, loopRes, string(config.GroundingModeAXOnly)) {
		t.Fatal("ax_only MUST block vendor_fallback images even on loopback")
	}
	// Legacy unscoped provider IDs must NEVER authorize screenshot uploads.
	imgCfg.Privacy.GrantAIProviderConsent("openai")
	if shouldSendPlannerImages(imgCfg, cloudRes, "vlm_only") {
		t.Fatal("legacy unscoped \"openai\" consent MUST NOT authorize vendor_fallback screenshot uploads")
	}
	imgCfg.Privacy.GrantAIProviderConsent("openai:screen")
	if !shouldSendPlannerImages(imgCfg, cloudRes, "vlm_only") {
		t.Fatal("\"openai:screen\" on openai vendor fallback MUST return true without Planner.SendImage")
	}
	if shouldSendPlannerImages(imgCfg, cloudRes, string(config.GroundingModeAXOnly)) {
		t.Fatal("ax_only MUST block vendor_fallback cloud images even with :screen consent")
	}

	// Qwen capability-scoped screen consent cases (no separate Planner.SendImage required).
	qwenCfg := config.DefaultConfig()
	qwenCfg.Provider.Active = config.ProviderQwen
	qwenRes := resolvedClassicPlanner{Source: "vendor_fallback", Endpoint: "https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions"}
	qwenCfg.Planner.SendImage = false
	qwenCfg.Privacy.GrantAIProviderConsent("qwen:screen")
	if !shouldSendPlannerImages(qwenCfg, qwenRes, "vlm_only") {
		t.Fatal("SendImage=false with qwen:screen MUST return true on vendor_fallback")
	}
	qwenLegacyCfg := config.DefaultConfig()
	qwenLegacyCfg.Provider.Active = config.ProviderQwen
	qwenLegacyCfg.Planner.SendImage = true
	qwenLegacyCfg.Privacy.GrantAIProviderConsent("qwen")
	if shouldSendPlannerImages(qwenLegacyCfg, qwenRes, "vlm_only") {
		t.Fatal("SendImage=true with legacy unscoped \"qwen\" MUST return false")
	}

	// Custom primary provider cases (mirrors internal/ui/ai_consent.go host classification).
	customCfg := config.DefaultConfig()
	customCfg.Provider.Active = config.ProviderCustom
	customDeepSeekRes := resolvedClassicPlanner{Source: "config.provider.custom", Endpoint: "https://api.deepseek.com/v1/chat/completions"}
	customUnknownRes := resolvedClassicPlanner{Source: "config.provider.custom", Endpoint: "https://llm.example.org/v1/chat/completions"}
	customLoopRes := resolvedClassicPlanner{Source: "config.provider.custom", Endpoint: "http://127.0.0.1:11434/v1/chat/completions"}
	if !shouldSendPlannerImages(customCfg, customLoopRes, "vlm_only") {
		t.Fatal("config.provider.custom loopback should allow images automatically")
	}
	if shouldSendPlannerImages(customCfg, customLoopRes, string(config.GroundingModeAXOnly)) {
		t.Fatal("ax_only MUST block config.provider.custom loopback images")
	}
	if shouldSendPlannerImages(customCfg, customDeepSeekRes, "vlm_only") {
		t.Fatal("config.provider.custom DeepSeek without :screen consent MUST return false")
	}
	customCfg.Privacy.GrantAIProviderConsent("deepseek")
	if shouldSendPlannerImages(customCfg, customDeepSeekRes, "vlm_only") {
		t.Fatal("legacy unscoped \"deepseek\" MUST NOT authorize custom screenshot uploads")
	}
	customCfg.Privacy.GrantAIProviderConsent("deepseek:screen")
	if !shouldSendPlannerImages(customCfg, customDeepSeekRes, "vlm_only") {
		t.Fatal("\"deepseek:screen\" MUST authorize config.provider.custom DeepSeek screenshot uploads")
	}
	if shouldSendPlannerImages(customCfg, customUnknownRes, "vlm_only") {
		t.Fatal("custom unknown host without custom:<host>:screen MUST return false")
	}
	customCfg.Privacy.GrantAIProviderConsent("custom:llm.example.org:screen")
	if !shouldSendPlannerImages(customCfg, customUnknownRes, "vlm_only") {
		t.Fatal("\"custom:llm.example.org:screen\" MUST authorize custom unknown host screenshot uploads")
	}
	// Even with Planner.SendImage=true, missing :screen consent on config.provider.custom must stay blocked.
	customNoConsent := config.DefaultConfig()
	customNoConsent.Provider.Active = config.ProviderCustom
	customNoConsent.Planner.SendImage = true
	if shouldSendPlannerImages(customNoConsent, customDeepSeekRes, "vlm_only") {
		t.Fatal("config.provider.custom without :screen consent MUST stay blocked even when Planner.SendImage=true")
	}
}

func TestV075StdinBootstrapExcludePIDsProgressAndWaitApproval(t *testing.T) {
	// 1. readStdinBootstrap strict validation.
	boot, _, err := readStdinBootstrap(strings.NewReader(`{"ticket_path":"/tmp/rt.ticket","prompt":"Open Notes"}`))
	if err != nil || boot.TicketPath != "/tmp/rt.ticket" || boot.Prompt != "Open Notes" {
		t.Fatalf("readStdinBootstrap valid failed: %+v err=%v", boot, err)
	}
	for _, bad := range []string{
		`{}`,
		`{"ticket_path":"/tmp/rt.ticket"}`,
		`{"ticket_path":"/tmp/rt.ticket","prompt":"x","extra":1}`,
		`{"ticket_path":"/tmp/rt.ticket","prompt":"` + strings.Repeat("a", maxStdinBootstrapBytes) + `"}`,
	} {
		if _, _, err := readStdinBootstrap(strings.NewReader(bad)); err == nil {
			t.Fatalf("expected invalid stdin bootstrap rejected: %q", bad[:min(len(bad), 40)])
		}
	}

	// 2. parseExcludePIDs merges and deduplicates.
	pids, err := parseExcludePIDs(100, "200, 100, 300")
	if err != nil || len(pids) != 3 || pids[0] != 100 || pids[1] != 200 || pids[2] != 300 {
		t.Fatalf("parseExcludePIDs unexpected: %v err=%v", pids, err)
	}
	if _, err := parseExcludePIDs(0, "abc"); err == nil {
		t.Fatal("expected non-integer exclude PID rejected")
	}

	// 3. emitProgressLine writes bounded sanitized JSON prefixed with DIVE_PROGRESS: including cost snapshot fields.
	var buf bytes.Buffer
	var mu sync.Mutex
	emitProgressLine(&buf, &mu, "awaiting_approval", 2, "Bearer sk-secret1234567890\nline2")
	emitProgressLine(&buf, &mu, "unknown_stage", 3, "ignored")
	out := buf.String()
	if !strings.HasPrefix(out, progressLinePrefix) || strings.Contains(out, "sk-secret1234567890") || strings.Contains(out, "unknown_stage") {
		t.Fatalf("unexpected progress output: %q", out)
	}
	var progJSON map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(strings.TrimSpace(out), progressLinePrefix)), &progJSON); err != nil {
		t.Fatalf("decode progress JSON: %v", err)
	}
	for _, k := range []string{"cost_nano_usd", "cost_tokens", "cost_priced_reqs", "cost_unpriced_reqs"} {
		if _, ok := progJSON[k]; !ok {
			t.Fatalf("progress JSON missing %q: %v", k, progJSON)
		}
	}

	// 4. waitApprovalActionResult: pending -> dispatching -> finished, plus epoch bump & unknown aborts.
	dir, err := os.MkdirTemp("", "dv-rt-wa-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	peer := ipc.PeerIdentity{PID: os.Getpid(), BinaryPath: "/test/rt"}
	auth := ipc.NewAuthenticator(30 * time.Second)
	sec, err := auth.RegisterPrincipal("rt-wa", domain.RoleRuntime, peer)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	var pollCount atomic.Int32
	var mode atomic.Int32 // 0=normal pending->dispatching->finished, 1=epoch bump, 2=unknown
	sock := filepath.Join(dir, "w.sock")
	srv, err := ipc.NewServer(ipc.ServerConfig{
		SocketPath:    sock,
		Authenticator: auth,
		PeerInspector: func(_ net.Conn) (ipc.PeerIdentity, error) { return peer, nil },
		Handler: func(_ context.Context, _ ipc.VerifiedPrincipal, msgType string, _ []byte) (any, error) {
			if msgType != ipc.MsgActionResult {
				return nil, ipc.ErrForbiddenRole
			}
			switch mode.Load() {
			case 1:
				return ipc.ActionResultResponse{ActionID: "a1", State: "pending", Epoch: 2}, nil
			case 2:
				return ipc.ActionResultResponse{ActionID: "a1", State: "unknown", Epoch: 1}, nil
			default:
				n := pollCount.Add(1)
				if n == 1 {
					return ipc.ActionResultResponse{ActionID: "a1", State: "pending", Epoch: 1}, nil
				}
				if n == 2 {
					return ipc.ActionResultResponse{ActionID: "a1", State: "dispatching", Epoch: 1}, nil
				}
				return ipc.ActionResultResponse{ActionID: "a1", State: "finished", Outcome: domain.OutcomeVerified, Epoch: 1}, nil
			}
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() { _ = srv.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cli, err := ipc.Dial(ctx, sock, "rt-wa", sec)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	got, err := waitApprovalActionResult(ctx, cli, "a1", 1, 5*time.Second)
	if err != nil || got.Outcome != domain.OutcomeVerified || got.Epoch != 1 {
		t.Fatalf("waitApprovalActionResult normal failed: got=%+v err=%v", got, err)
	}
	mode.Store(1)
	if _, err := waitApprovalActionResult(ctx, cli, "a1", 1, 2*time.Second); err == nil || !strings.Contains(err.Error(), "epoch changed") {
		t.Fatalf("expected epoch bump abort, got %v", err)
	}
	mode.Store(2)
	if _, err := waitApprovalActionResult(ctx, cli, "a1", 1, 2*time.Second); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("expected unknown state abort, got %v", err)
	}
}
