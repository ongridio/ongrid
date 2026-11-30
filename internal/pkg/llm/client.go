// Package llm is the real OpenAI-backed chat/tool-calling client.
//
// Red line: no provider abstraction — interface follows OpenAI's
// shape. SDK is github.com/sashabaranov/go-openai.
//
// Red line: Prom metric labels MUST NOT contain user_id / org_id /
// session_id. Allowed labels: model, kind, result.
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/ongridio/ongrid/internal/pkg/tracing"
	"github.com/ongridio/ongrid/internal/pkg/zhipuauth"
)

// Sentinel errors.
var (
	// ErrBudgetExceeded is returned when the daily token budget is hit.
	ErrBudgetExceeded = errors.New("llm: budget exceeded")
	// ErrNoAPIKey is returned by the noop client when OPENAI_API_KEY is unset.
	ErrNoAPIKey = errors.New("llm: OPENAI_API_KEY not set")
)

// defaultTimeout is the fallback for callers that build a Chat request
// without putting a deadline on their context. 120s is the project-wide
// unification floor — short enough that a stuck request still gives up
// on a human-grade timescale, long enough that the slowest mainstream
// reasoning model finishes a tool-rich turn without false-failing
// (Anthropic Opus 4.x extended, DeepSeek v4 reasoning, GPT-5.x). The
// 30s prior default broke once the cluster default moved to DeepSeek.
const defaultTimeout = 120 * time.Second

// Config is the LLM client configuration.
//
// BaseURL is optional and lets us point at Azure / Fireworks / a local vLLM
// without reshaping the interface. Timeout applies when the caller's ctx has
// no deadline; default is 120s.
type Config struct {
	Provider              string
	ReasoningCapabilities map[string]ReasoningCapability
	TLSInsecure           bool
	APIKey                string
	Model                 string
	BaseURL               string
	Timeout               time.Duration
}

// Message is one entry in the chat completions messages array. The shape is
// OpenAI-flavored on purpose (no provider abstraction).
//
// Role semantics:
//   - "user" : user prompt; Content is required.
//   - "assistant" : model output; Content may be empty when ToolCalls is set.
//   - "tool" : tool result; ToolCallID references the assistant tool call;
//     ToolName is an optional hint for logs.
//   - "system" : system prompt; Content is required.
type Message struct {
	// ReasoningContent 保留模型返回的协议字段，供后续工具调用回传；不作为用户可见正文。
	ReasoningContent string
	Role             string
	Content          string
	ToolCalls        []ToolCall
	ToolCallID       string
	ToolName         string
	Images           []ImageInput
}

type ImageInput struct {
	Name     string
	MIMEType string
	Data     string
}

// ToolCall is one tool invocation requested by the assistant.
type ToolCall struct {
	ID   string          // provider-assigned id, e.g. "call_abc"
	Name string          // tool name
	Args json.RawMessage // arguments JSON blob as produced by the model
}

// ToolSchema is the JSON-Schema description of a tool exposed to the model.
// Parameters is projected for provider compatibility; execution must validate
// arguments against the original JSON Schema.
type ToolSchema struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

// Usage captures token counts as reported by OpenAI.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// ChatReq is the input to Client.Chat.
//
// Provider is the optional provider override (e.g. "openai", "anthropic",
// "zhipu", "gemini"). Empty → router uses the default provider. The
// non-multi-provider single-client path ignores Provider.
type ChatReq struct {
	onProgress      func(GenerationProgress)
	idleTimeout     time.Duration
	MaxOutput       int
	ReasoningEffort string
	Model           string
	Provider        string
	Messages        []Message
	Tools           []ToolSchema
	DisableTools    bool // Summary-only turns forbid provider tool calls, including tools inferred from history.
	Temperature     float32
	UserID          uint64 // optional; used for budget scoping + logging only
}

// ChatResp is the output of Client.Chat.
type ChatResp struct {
	Assistant    Message // role=assistant; may have empty Content + non-empty ToolCalls
	Usage        Usage
	FinishReason string
}

// BudgetChecker gates Chat requests against a token budget. Called with an
// estimated prompt size BEFORE the network call; Record is called AFTER
// success with the actual Usage. A nil BudgetChecker means no limit.
type BudgetChecker interface {
	Check(ctx context.Context, userID uint64, estPromptTokens int) error
	Record(ctx context.Context, userID uint64, usage Usage) error
}

// Client is the LLM client surface consumed by the AIOps agent.
type Client interface {
	Chat(ctx context.Context, req ChatReq) (*ChatResp, error)
}

// TimeoutProvider returns the current default LLM request timeout. It is used
// only when the caller did not already establish a deadline; explicit workflow
// and tool deadlines remain authoritative.
type TimeoutProvider func(ctx context.Context) time.Duration

// WithDefaultTimeout wraps a client with a runtime-configurable default
// deadline. The wrapper is deliberately outside provider routing, so one
// setting applies equally to every configured OpenAI-compatible provider.
func WithDefaultTimeout(inner Client, provider TimeoutProvider) Client {
	if inner == nil || provider == nil {
		return inner
	}
	return timeoutClient{inner: inner, provider: provider}
}

type timeoutClient struct {
	inner    Client
	provider TimeoutProvider
}

func (c timeoutClient) Chat(ctx context.Context, req ChatReq) (*ChatResp, error) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline && req.onProgress == nil {
		return c.inner.Chat(ctx, req)
	}
	timeout := c.provider(ctx)
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	if req.onProgress != nil {
		req.idleTimeout = timeout
		return c.inner.Chat(ctx, req)
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return c.inner.Chat(callCtx, req)
}

// Resolver supplies the LLM credentials at call time. The seam exists so
// admin-editable settings (system_settings table, biz/setting service)
// can override the env-derived bootstrap values without restarting the
// manager. An empty string from any field means "fall back to the env-
// configured value".
//
// The implementation is expected to be cheap (an in-memory cache lookup);
// a small TTL cache lives inside the LLM client so even a slow Resolver
// does not block hot Chat() paths.
type Resolver interface {
	Resolve(ctx context.Context) (apiKey, model, baseURL string, err error)
}

// New builds a Client.
//
// If cfg.APIKey is empty, a noop client is returned whose Chat always fails
// with ErrNoAPIKey (useful for local dev without OPENAI_API_KEY).
//
// Metrics are registered on reg; pass nil to register on the default
// registerer (a warn is logged once).
//
// NOTE: logger is derived from slog.Default() to keep the 3-arg signature
// frozen in The agent-loop caller can still inject its own slog
// attrs via the ctx-carried logger if desired.
func New(cfg Config, budget BudgetChecker, reg *prometheus.Registry) Client {
	return NewWithResolver(cfg, nil, budget, reg)
}

// NewWithResolver is New with an optional dynamic credential source. The
// resolver, when non-nil, is queried before each Chat call (with a small
// internal TTL cache) and its non-empty fields override cfg. Empty fields
// fall back to cfg, which itself was env-seeded at startup.
//
// When the effective API key is empty (neither resolver nor cfg has one),
// Chat returns ErrNoAPIKey — the same behaviour as the noop client.
func NewWithResolver(cfg Config, resolver Resolver, budget BudgetChecker, reg *prometheus.Registry) Client {
	log := slog.Default().With(slog.String("component", "llm"))

	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}

	// With no resolver and no env key, fall back to noop so callers see a
	// clean ErrNoAPIKey instead of a confusing 401 from the OpenAI SDK.
	if resolver == nil && cfg.APIKey == "" {
		log.Warn("OPENAI_API_KEY empty and no Resolver wired — returning noop client; Chat will fail with ErrNoAPIKey")
		return &noopClient{}
	}

	return &openaiClient{
		cfg:        cfg,
		resolver:   resolver,
		budget:     budget,
		metrics:    newMetrics(reg, log),
		log:        log,
		resolveTTL: 60 * time.Second,
	}
}

type openaiClient struct {
	cfg      Config
	resolver Resolver
	budget   BudgetChecker
	metrics  *metrics
	log      *slog.Logger

	// SDK clients are keyed by (apiKey, baseURL) so a settings change
	// transparently swaps the underlying *openai.Client without us having
	// to rebuild it on every Chat.
	sdkMu    sync.Mutex
	sdkCache map[sdkKey]*openai.Client

	// Resolver TTL cache so hot paths don't pay the DB round-trip per call.
	resolveTTL time.Duration
	resolveMu  sync.Mutex
	resolved   resolvedCreds
	resolvedAt time.Time

	// noSampling records models discovered at runtime to reject custom
	// sampling params (temperature / top_p / n / penalties) — the OpenAI
	// reasoning families (o-series, gpt-5.x) fix these at 1/0 and 400 on any
	// other value. Seeded reactively from CreateChatCompletion's "params
	// fixed at 1" rejection so every later call for that model proactively
	// omits the params instead of eating a failed round-trip. Read alongside
	// the isReasoningModel name heuristic. Keyed by the raw model string.
	noSamplingMu sync.RWMutex
	noSampling   map[string]bool
}

type sdkKey struct {
	apiKey  string
	baseURL string
}

type resolvedCreds struct {
	apiKey  string
	model   string
	baseURL string
}

// effectiveCreds returns the credentials for the next Chat. Resolver values
// override cfg per-field; missing/empty resolver fields fall back to the
// env-seeded cfg. The result is cached for resolveTTL.
func (c *openaiClient) effectiveCreds(ctx context.Context) (string, string, string, error) {
	if c.resolver == nil {
		return c.cfg.APIKey, c.cfg.Model, c.cfg.BaseURL, nil
	}
	c.resolveMu.Lock()
	defer c.resolveMu.Unlock()
	if !c.resolvedAt.IsZero() && time.Since(c.resolvedAt) < c.resolveTTL {
		return c.resolved.apiKey, c.resolved.model, c.resolved.baseURL, nil
	}
	apiKey, model, baseURL, err := c.resolver.Resolve(ctx)
	if err != nil {
		// Soft-fail: log and fall back to cfg so a transient DB hiccup
		// does not break the chat surface.
		c.log.Warn("resolver failed; falling back to env-seeded cfg", slog.Any("err", err))
		apiKey, model, baseURL = "", "", ""
	}
	if apiKey == "" {
		apiKey = c.cfg.APIKey
	}
	if model == "" {
		model = c.cfg.Model
	}
	if baseURL == "" {
		baseURL = c.cfg.BaseURL
	}
	c.resolved = resolvedCreds{apiKey: apiKey, model: model, baseURL: baseURL}
	c.resolvedAt = time.Now()
	return apiKey, model, baseURL, nil
}

// sdkFor returns a cached *openai.Client for the (apiKey, baseURL) pair.
// The cache survives forever (it tops out at a handful of entries even
// across a year of edits) but the value count is small enough to ignore.
//
// For Zhipu (open.bigmodel.cn) we install a custom HTTP transport that
// rewrites Authorization to a freshly-signed JWT on every request
// (raw <id>.<secret>) gets rejected by Zhipu's v4 endpoints with
// 401). The SDK's static apiKey field becomes irrelevant — our
// transport always overrides — but we still feed it the raw key so the
// (apiKey, baseURL) cache key stays stable across calls.
func (c *openaiClient) sdkFor(apiKey, baseURL string) *openai.Client {
	baseURL = normalizeOpenAIBaseURL(baseURL)
	k := sdkKey{apiKey: apiKey, baseURL: baseURL}
	c.sdkMu.Lock()
	defer c.sdkMu.Unlock()
	if c.sdkCache == nil {
		c.sdkCache = make(map[sdkKey]*openai.Client)
	}
	if sdk, ok := c.sdkCache[k]; ok {
		return sdk
	}
	sdkCfg := openai.DefaultConfig(apiKey)
	if baseURL != "" {
		sdkCfg.BaseURL = baseURL
	}
	transport := http.RoundTripper(&responsesTransport{base: &deepSeekReasoningTransport{base: NewHTTPTransport(c.cfg.TLSInsecure)}})
	if zhipuauth.LooksLikeZhipuURL(baseURL) && zhipuauth.LooksLikeZhipuKey(apiKey) {
		sdkCfg.HTTPClient = &http.Client{
			Transport: &zhipuJWTTransport{apiKey: apiKey, base: transport},
		}
	} else {
		sdkCfg.HTTPClient = &http.Client{Transport: transport}
	}
	sdk := openai.NewClientWithConfig(sdkCfg)
	c.sdkCache[k] = sdk
	return sdk
}

// normalizeOpenAIBaseURL prepares a user-supplied base URL for the
// go-openai SDK. The SDK builds every request as
// TrimRight(BaseURL,"/") + "/chat/completions" — it does NOT insert a
// "/v1" version segment. OpenAI's own default base URL already ends in
// "/v1", and so does every hosted provider's documented endpoint, so the
// SDK works as long as the configured base URL carries that segment.
//
// Operators pointing the Custom (OpenAI-compatible) provider at a local
// Ollama / LM Studio / vLLM box routinely paste just the bare address
// they use everywhere else — e.g. "http://192.168.8.5:11434". The SDK
// then POSTs to ".../chat/completions", which Ollama serves nothing on
// (its OpenAI-compatible route is "/v1/chat/completions"), so the request
// 404s and the chat surfaces a "stream error". When the base URL has no
// path of its own we append "/v1" so the request lands on the
// OpenAI-compatible route. A URL that already carries a path (".../v1",
// ".../openai", a gateway prefix) is trusted verbatim — named providers
// whose defaults include "/v1" are therefore untouched.
func normalizeOpenAIBaseURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		// Malformed / scheme-less input: leave as-is so the SDK surfaces
		// the real error rather than us silently reshaping garbage.
		return s
	}
	if strings.Trim(u.Path, "/") == "" {
		u.Path = "/v1"
		return u.String()
	}
	return s
}

// zhipuJWTTransport rewrites the Authorization header on every outbound
// request to a freshly-signed Zhipu JWT (TTL 1h). go-openai's stock
// Authorization header (raw apiKey as Bearer) is silently dropped in
// favour of ours.
type zhipuJWTTransport struct {
	apiKey string
	base   http.RoundTripper
}

func (t *zhipuJWTTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := zhipuauth.SignJWT(t.apiKey, time.Hour)
	if err != nil {
		return nil, err
	}
	// Clone first — Go's RoundTripper contract forbids mutating the
	// request the caller passed in (some HTTP middleware reuses it).
	cloned := req.Clone(req.Context())
	cloned.Header.Set("Authorization", "Bearer "+token)
	return t.base.RoundTrip(cloned)
}

// Chat implements Client.
func (c *openaiClient) Chat(ctx context.Context, req ChatReq) (result *ChatResp, retErr error) {
	// Resolve effective credentials for this call. Resolver overrides cfg;
	// empty fields fall back to cfg (env-seeded at startup).
	apiKey, defaultModel, baseURL, _ := c.effectiveCreds(ctx)
	model := req.Model
	if model == "" {
		model = defaultModel
	}
	span, callbackOwned := tracing.ModelCallbackSpan(ctx)
	if !callbackOwned {
		ctx, span = otel.Tracer("github.com/ongridio/ongrid/internal/pkg/llm").Start(ctx, "chat "+model, trace.WithSpanKind(trace.SpanKindClient))
		defer func() { tracing.EndSpan(span, retErr) }()
	}
	span.SetAttributes(attribute.String("gen_ai.operation.name", "chat"), attribute.String("gen_ai.request.model", model))
	if req.Provider != "" {
		span.SetAttributes(attribute.String("gen_ai.provider.name", req.Provider))
	}
	if apiKey == "" {
		return nil, ErrNoAPIKey
	}

	// 1. Budget gate BEFORE any network call.
	if c.budget != nil {
		if err := c.budget.Check(ctx, req.UserID, estimatePromptTokens(req.Messages)); err != nil {
			c.metrics.requestsTotal.WithLabelValues(model, "budget_exceeded").Inc()
			// Never log user content — we only note the fact and the user bucket.
			c.log.Warn("llm budget check refused",
				slog.Uint64("user_id", req.UserID),
				slog.String("model", model),
			)
			return nil, err
		}
	}

	// 2. Translate to openai.ChatCompletionRequest.
	sdkReq, err := c.toOpenAIReq(req, model)
	if err != nil {
		return nil, fmt.Errorf("llm: build request: %w", err)
	}
	effort := req.ReasoningEffort
	if effort == "" {
		effort = "default"
	}
	// Record the request choice, not an inferred provider compute budget.
	span.SetAttributes(attribute.String("ongrid.llm.reasoning_effort", effort))
	if !callbackOwned {
		tracing.RecordAgentContent(span, "input.value", sdkReq.Messages)
	}

	// Streaming calls renew their idle timeout on model output. Other calls retain their deadline.
	callCtx := ctx
	if req.onProgress != nil {
		idle := req.idleTimeout
		if idle <= 0 {
			idle = c.cfg.Timeout
		}
		var stop func()
		callCtx, stop = withGenerationStream(ctx, idle, req.onProgress)
		defer stop()
	} else if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, c.cfg.Timeout)
		defer cancel()
	}

	// 4. Issue the request through the SDK matching the resolved creds.
	callCtx = context.WithValue(callCtx, reasoningCapabilityKey{}, c.reasoningCapability(req.Provider, model))
	sdk := c.sdkFor(apiKey, baseURL)
	start := time.Now()
	sdkResp, err := sdk.CreateChatCompletion(callCtx, sdkReq)

	// Reactive self-heal for reasoning models the name heuristic did not
	// catch (custom gateway aliases like "gpt-5.6-sol"). These fix
	// temperature/top_p/n at 1 and penalties at 0, and 400 on any other
	// value. If that's what we hit AND we actually sent a sampling param,
	// remember the model, strip the params, and retry once. Safe: this is
	// still the single completion call — no tool has executed yet, so the
	// no-retry-on-tools rule below does not apply.
	if err != nil && isSamplingParamError(err) && hasCustomSampling(sdkReq) {
		c.rememberNoSampling(model)
		stripSamplingParams(&sdkReq)
		c.log.Warn("llm: model rejects custom sampling params; retrying without them",
			slog.String("model", model))
		sdkResp, err = sdk.CreateChatCompletion(callCtx, sdkReq)
	}

	dur := time.Since(start)
	c.metrics.requestSeconds.WithLabelValues(model).Observe(dur.Seconds())

	if err != nil {
		// An interrupted response body can report EOF instead of the watchdog cause.
		if cause := context.Cause(callCtx); cause != nil && !errors.Is(err, cause) {
			err = errors.Join(cause, err)
		}
		// 5. Error path — no Record, no retry (tools not idempotent).
		c.metrics.requestsTotal.WithLabelValues(model, "error").Inc()
		c.log.Error("llm chat completion failed",
			slog.String("model", model),
			slog.Duration("duration", dur),
			slog.Any("err", err),
		)
		return nil, fmt.Errorf("llm: chat completion: %w", err)
	}

	if len(sdkResp.Choices) == 0 {
		c.metrics.requestsTotal.WithLabelValues(model, "error").Inc()
		return nil, fmt.Errorf("llm: empty choices in response")
	}

	// 6. Translate response back.
	assistant, err := fromOpenAIMessage(sdkResp.Choices[0].Message)
	if err != nil {
		c.metrics.requestsTotal.WithLabelValues(model, "error").Inc()
		return nil, fmt.Errorf("llm: decode assistant message: %w", err)
	}
	if req.DisableTools && len(assistant.ToolCalls) > 0 {
		c.metrics.requestsTotal.WithLabelValues(model, "error").Inc()
		return nil, fmt.Errorf("llm: provider returned tool calls while tools were disabled")
	}
	usage := Usage{
		PromptTokens:     sdkResp.Usage.PromptTokens,
		CompletionTokens: sdkResp.Usage.CompletionTokens,
		TotalTokens:      sdkResp.Usage.TotalTokens,
	}
	span.SetAttributes(attribute.String("gen_ai.response.model", sdkResp.Model),
		attribute.String("gen_ai.response.id", sdkResp.ID),
		attribute.Int("gen_ai.usage.input_tokens", usage.PromptTokens),
		attribute.Int("gen_ai.usage.output_tokens", usage.CompletionTokens),
		attribute.Int("gen_ai.usage.total_tokens", usage.TotalTokens))

	c.metrics.tokensTotal.WithLabelValues(model, "prompt").Add(float64(usage.PromptTokens))
	c.metrics.tokensTotal.WithLabelValues(model, "completion").Add(float64(usage.CompletionTokens))
	c.metrics.requestsTotal.WithLabelValues(model, "success").Inc()

	// 7. Record actual usage for the budget.
	if c.budget != nil {
		if rerr := c.budget.Record(ctx, req.UserID, usage); rerr != nil {
			// Recording failures must not fail the user's request.
			c.log.Warn("llm budget record failed",
				slog.Uint64("user_id", req.UserID),
				slog.Any("err", rerr),
			)
		}
	}

	// 8. Structured log — NEVER the message content; only shape + usage.
	c.log.Info("llm chat completion",
		slog.String("model", model),
		slog.Uint64("user_id", req.UserID),
		slog.Int("prompt_tokens", usage.PromptTokens),
		slog.Int("completion_tokens", usage.CompletionTokens),
		slog.Int("total_tokens", usage.TotalTokens),
		slog.Int("tool_calls", len(assistant.ToolCalls)),
		slog.Duration("duration", dur),
	)

	if !callbackOwned && len(sdkResp.Choices) > 0 {
		tracing.RecordAgentContent(span, "output.value", sdkResp.Choices[0].Message)
	}
	return &ChatResp{Assistant: assistant, Usage: usage, FinishReason: string(sdkResp.Choices[0].FinishReason)}, nil
}

// toOpenAIReq translates the public ChatReq to the SDK request shape.
func (c *openaiClient) toOpenAIReq(req ChatReq, model string) (openai.ChatCompletionRequest, error) {
	if err := c.reasoningCapability(req.Provider, model).Validate(req.Provider, model, req.ReasoningEffort); err != nil {
		return openai.ChatCompletionRequest{}, err
	}
	// Reasoning models (o-series, gpt-5.x) fix temperature/top_p/n at 1 and
	// 400 on any other value, so we must NOT send a temperature for them.
	// A zero Temperature is dropped by the SDK's `omitempty` tag, letting the
	// provider apply its fixed default. Every other (chat-completion) model
	// keeps the deterministic 0.1 default the AIOps loop relies on.
	//
	// isReasoningModel is the fast path for known families; noSampling is the
	// reactively-learned set for gateway aliases the heuristic missed.
	temp := req.Temperature
	if temp == 0 && !isReasoningModel(model) && !c.modelRejectsSampling(model) {
		temp = 0.1
	}
	if isReasoningModel(model) || c.modelRejectsSampling(model) || req.ReasoningEffort != "" {
		temp = 0
	}

	msgs := make([]openai.ChatCompletionMessage, 0, len(req.Messages))
	for i, m := range req.Messages {
		sm, err := toOpenAIMessage(m)
		if err != nil {
			return openai.ChatCompletionRequest{}, fmt.Errorf("message[%d]: %w", i, err)
		}
		msgs = append(msgs, sm)
	}

	var tools []openai.Tool
	if len(req.Tools) > 0 {
		tools = make([]openai.Tool, 0, len(req.Tools))
		for i, t := range req.Tools {
			params, err := modelToolParameters(t.Parameters)
			if err != nil {
				return openai.ChatCompletionRequest{}, fmt.Errorf("tool[%d] %q parameters: %w", i, t.Name, err)
			}
			tools = append(tools, openai.Tool{
				Type: openai.ToolTypeFunction,
				Function: &openai.FunctionDefinition{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  params,
				},
			})
		}
	}

	var toolChoice any // SDK uses a union: string or named-tool object.
	if req.DisableTools {
		tools = nil
		toolChoice = "none"
	}
	sdkReq := openai.ChatCompletionRequest{
		Model:           model,
		Messages:        msgs,
		Tools:           tools,
		ToolChoice:      toolChoice,
		Temperature:     temp,
		ReasoningEffort: req.ReasoningEffort,
	}
	if c.cfg.Provider == ProviderOpenAI {
		sdkReq.MaxCompletionTokens = req.MaxOutput
	} else {
		sdkReq.MaxTokens = req.MaxOutput
	}
	return sdkReq, nil
}

func toOpenAIMessage(m Message) (openai.ChatCompletionMessage, error) {
	out := openai.ChatCompletionMessage{
		ReasoningContent: m.ReasoningContent,
		Role:             m.Role,
		Content:          m.Content,
		Name:             m.ToolName,
		ToolCallID:       m.ToolCallID,
	}
	if len(m.Images) > 0 {
		out.Content = ""
		if m.Content != "" {
			out.MultiContent = append(out.MultiContent, openai.ChatMessagePart{Type: openai.ChatMessagePartTypeText, Text: m.Content})
		}
		for _, image := range m.Images {
			out.MultiContent = append(out.MultiContent, openai.ChatMessagePart{
				Type:     openai.ChatMessagePartTypeImageURL,
				ImageURL: &openai.ChatMessageImageURL{URL: "data:" + image.MIMEType + ";base64," + image.Data, Detail: openai.ImageURLDetailAuto},
			})
		}
	}
	if len(m.ToolCalls) > 0 {
		out.ToolCalls = make([]openai.ToolCall, 0, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			out.ToolCalls = append(out.ToolCalls, openai.ToolCall{
				ID:   tc.ID,
				Type: openai.ToolTypeFunction,
				Function: openai.FunctionCall{
					Name:      tc.Name,
					Arguments: string(tc.Args),
				},
			})
		}
	}
	return out, nil
}

func fromOpenAIMessage(m openai.ChatCompletionMessage) (Message, error) {
	out := Message{
		ReasoningContent: m.ReasoningContent,
		Role:             m.Role,
		Content:          m.Content,
		ToolName:         m.Name,
		ToolCallID:       m.ToolCallID,
	}
	if len(m.ToolCalls) > 0 {
		out.ToolCalls = make([]ToolCall, 0, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			args := json.RawMessage(tc.Function.Arguments)
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{
				ID:   tc.ID,
				Name: tc.Function.Name,
				Args: args,
			})
		}
	}
	return out, nil
}

// isReasoningModel reports whether model is an OpenAI-style reasoning model
// that fixes its sampling params (temperature / top_p / n at 1, penalties at
// 0) and rejects any override with a 400. Matched by name family so the
// common cases skip a doomed round-trip; anything this misses is still caught
// reactively by isSamplingParamError + the noSampling cache.
//
// Covered families:
//   - OpenAI o-series: o1, o1-mini, o3, o3-mini, o4-mini, …
//   - GPT-5 family: gpt-5, gpt-5.5, gpt-5-mini, gpt-5.6-sol, … (all reasoning)
//   - Kimi K2/K3 families: kimi-k2.5, kimi-k2.6, kimi-k3, …
//   - Any name tagged "reasoner"/"reasoning" (e.g. deepseek-reasoner)
func isReasoningModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return false
	}
	switch {
	case m == "o1" || m == "o3" || m == "o4":
		return true
	case strings.HasPrefix(m, "o1-") || strings.HasPrefix(m, "o3-") || strings.HasPrefix(m, "o4-"):
		return true
	case strings.HasPrefix(m, "gpt-5"):
		return true
	case strings.HasPrefix(m, "kimi-k2") || strings.HasPrefix(m, "kimi-k3"):
		return true
	case strings.Contains(m, "reasoner") || strings.Contains(m, "reasoning"):
		return true
	}
	return false
}

// modelRejectsSampling reports whether we've reactively learned that model
// 400s on custom sampling params. Complements the isReasoningModel heuristic.
func (c *openaiClient) modelRejectsSampling(model string) bool {
	if model == "" {
		return false
	}
	c.noSamplingMu.RLock()
	defer c.noSamplingMu.RUnlock()
	return c.noSampling[model]
}

// rememberNoSampling records that model rejects custom sampling params so
// later calls omit them up front.
func (c *openaiClient) rememberNoSampling(model string) {
	if model == "" {
		return
	}
	c.noSamplingMu.Lock()
	defer c.noSamplingMu.Unlock()
	if c.noSampling == nil {
		c.noSampling = make(map[string]bool)
	}
	c.noSampling[model] = true
}

// isSamplingParamError reports whether err is a provider 400 rejecting a
// sampling param (temperature/top_p/n/penalties) as unsupported/fixed — the
// signature of a reasoning model. Matched on message text because the shape
// differs across the OpenAI-compatible gateways we front (dmxapi, Azure, …).
func isSamplingParamError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "temperature") &&
		!strings.Contains(msg, "top_p") &&
		!strings.Contains(msg, "sampling") {
		return false
	}
	return strings.Contains(msg, "fixed at 1") ||
		strings.Contains(msg, "only 1 is allowed") ||
		strings.Contains(msg, "beta-limitations") ||
		strings.Contains(msg, "only the default") ||
		strings.Contains(msg, "does not support") ||
		strings.Contains(msg, "unsupported value") ||
		strings.Contains(msg, "unsupported_value")
}

// hasCustomSampling reports whether req carries any sampling param that a
// reasoning model would reject. Guards the reactive retry so we only re-issue
// when stripping the params can actually change the outcome.
func hasCustomSampling(req openai.ChatCompletionRequest) bool {
	return req.Temperature != 0 || req.TopP != 0 || req.N != 0 ||
		req.PresencePenalty != 0 || req.FrequencyPenalty != 0
}

// stripSamplingParams zeroes every sampling param so the SDK's `omitempty`
// tags drop them from the wire, letting a reasoning model apply its fixed
// defaults.
func stripSamplingParams(req *openai.ChatCompletionRequest) {
	req.Temperature = 0
	req.TopP = 0
	req.N = 0
	req.PresencePenalty = 0
	req.FrequencyPenalty = 0
}

// estimatePromptTokens is a cheap pre-call estimate: ~4 chars per token is a
// common rule of thumb for English, plus a fixed overhead per message for
// role/tool framing. Good enough to gate budgets; real billing is the Usage
// we get back.
func estimatePromptTokens(msgs []Message) int {
	const perMsgOverhead = 4
	total := 0
	for _, m := range msgs {
		total += perMsgOverhead
		total += len(m.Content) / 4
		total += len(m.Images) * 256
		total += len(m.ReasoningContent) / 4
		for _, tc := range m.ToolCalls {
			total += len(tc.Name) / 4
			total += len(tc.Args) / 4
		}
	}
	return total
}
