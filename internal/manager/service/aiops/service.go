// Package aiops is the manager/aiops service layer. It exposes HTTP
// entrypoints for chat sessions + messages; all business logic (agent loop,
// tool dispatch, persistence) lives in biz/aiops.
//
// Ownership model: every session has a single owning user_id.
// Non-owners get ErrNotFound (not ErrForbidden) to avoid leaking session
// existence. Admins bypass the ownership check — the handler passes the
// caller's role through, and the service re-reads the session to pick the
// owning user_id for the agent call.
package aiops

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/ongridio/ongrid/internal/manager/biz/toolresult"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/aiops"
	"github.com/ongridio/ongrid/internal/manager/biz/aiops/chatprotocol"
	chatruntime "github.com/ongridio/ongrid/internal/manager/biz/aiops/runtime/contract"
	model "github.com/ongridio/ongrid/internal/manager/model/aiops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/llm"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// RoleAdmin / RoleViewer mirror iam/model.Role* without crossing the BC
// boundary. adds RoleViewer for the read-only role.
// Kept in sync by convention (see server/edge for the same rationale).
const (
	RoleAdmin  = "admin"
	RoleViewer = "viewer"
)

// Service bundles the agent + session repo. Handlers call into it with the
// caller's user-id + role; ownership enforcement lives here.
type APMSourceResolver interface {
	ResolveAPMSource(context.Context, model.APMSourceTarget) *model.APMSourceScope
}

type Service struct {
	results           *toolresult.Usecase
	checkPageIncident func(context.Context, Caller, uint64) error
	apmSource         APMSourceResolver
	runtime           RuntimeHandler
	sessions          biz.SessionRepo
	attachments       biz.AttachmentRepo
	modelCatalog      modelCapabilityCatalog
	proposals         biz.MutatingProposalRepo
	usage             *biz.UsageUsecase
	log               *slog.Logger

	// cancels maps an in-flight turn's session id to its cancel func, so an
	// explicit user "stop" (Esc) can interrupt the turn. This is needed
	// BECAUSE runChat detaches the turn from the HTTP request ctx
	// (WithoutCancel, so a refresh doesn't kill it, HLD-021) — passive
	// disconnect no longer cancels, so stopping requires an explicit signal.
	cancelMu sync.Mutex
	cancels  map[string]context.CancelFunc
}

// RuntimeHandler is the narrow contract the service depends on for the
// runtime router. Version implementations satisfy it by structural typing.
// The seam is a service-private interface so unit tests can inject a
// fake without standing up the full graph + tool decorator chain.
type RuntimeHandler interface {
	Handle(ctx context.Context, req *chatruntime.Request) (*chatruntime.Reply, error)
}

// New 构造唯一 Graph 聊天入口；runtime 不可用时调用明确失败，不回退旧循环。
func New(runtime RuntimeHandler, sessions biz.SessionRepo, usage *biz.UsageUsecase, log *slog.Logger) *Service {
	return &Service{runtime: runtime, sessions: sessions, usage: usage, log: log, cancels: map[string]context.CancelFunc{}}
}

// SetMutatingProposalRepo wires the ReviewGate proposal audit reader after
// the repo has been constructed in cmd. Without the dependency the HTTP endpoint fails
// closed with ErrNotWiredYet until wired.
func (s *Service) SetMutatingProposalRepo(repo biz.MutatingProposalRepo) {
	s.proposals = repo
}

// SetAttachmentRepo enables private chat image upload and retrieval.
func (s *Service) SetAttachmentRepo(repo biz.AttachmentRepo) { s.attachments = repo }

type modelCapabilityCatalog interface {
	Providers() []llm.ProviderInfo
	Default() (string, string)
}

func (s *Service) SetModelCatalog(catalog modelCapabilityCatalog) { s.modelCatalog = catalog }

func (s *Service) modelProviders(ctx context.Context) []llm.ProviderInfo {
	if catalog, ok := s.modelCatalog.(interface {
		ProvidersContext(context.Context) []llm.ProviderInfo
	}); ok {
		return catalog.ProvidersContext(ctx)
	}
	return s.modelCatalog.Providers()
}

func (s *Service) validateReasoningEffort(ctx context.Context, provider, model, effort string) error {
	if effort == "" {
		return nil
	}
	if s.modelCatalog != nil {
		for _, entry := range s.modelProviders(ctx) {
			if entry.ID == provider {
				return entry.Reasoning(model).Validate(provider, model, effort)
			}
		}
	}
	return llm.ValidateReasoningEffort(provider, model, effort)
}

func (s *Service) validateWindow(ctx context.Context, version, provider, model string, window int) error {
	if window == 0 {
		return nil
	}
	if version == "v3" && s.modelCatalog != nil {
		for _, p := range s.modelProviders(ctx) {
			if p.ID == provider && p.ContextWindows[model].Supports(window) {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: unsupported context window for this model", errs.ErrInvalid)
}

func (s *Service) UploadAttachment(ctx context.Context, caller Caller, sessionID, name, mimeType string, size int64, src io.Reader) (*model.Attachment, error) {
	if caller.IsViewer() {
		return nil, errs.ErrForbidden
	}
	if _, err := s.GetSession(ctx, caller, sessionID); err != nil {
		return nil, err
	}
	if s.attachments == nil {
		return nil, errs.ErrNotWiredYet
	}
	_, _ = s.attachments.CleanupExpiredAttachments(ctx, time.Now().UTC())
	return s.attachments.CreateAttachment(ctx, sessionID, caller.UserID, name, mimeType, size, src)
}

func (s *Service) GetAttachment(ctx context.Context, caller Caller, sessionID, attachmentID string) (*model.Attachment, error) {
	if _, err := s.GetSession(ctx, caller, sessionID); err != nil {
		return nil, err
	}
	if s.attachments == nil {
		return nil, errs.ErrNotWiredYet
	}
	return s.attachments.GetAttachment(ctx, sessionID, attachmentID, caller.UserID, caller.IsAdmin())
}

// Caller is the authenticated identity that invoked the HTTP request.
type Caller struct {
	UserID uint64
	Role   string
}

// IsAdmin reports whether the caller has the admin role.
func (c Caller) IsAdmin() bool { return c.Role == RoleAdmin }

// IsViewer reports whether the caller is the read-only role
// Used by mutating endpoints (create / send / ack / agent
// CRUD) to refuse the action before touching storage.
func (c Caller) IsViewer() bool { return c.Role == RoleViewer }

// ListMutatingProposals returns global ReviewGate proposal audit rows.
// This is admin-only because rows include raw tool arguments from all users.
func (s *Service) ListMutatingProposals(ctx context.Context, caller Caller, f biz.MutatingProposalFilter) ([]*model.MutatingProposal, int64, error) {
	if !caller.IsAdmin() {
		return nil, 0, errs.ErrForbidden
	}
	if s.proposals == nil {
		return nil, 0, errs.ErrNotWiredYet
	}
	f.ToolName = strings.TrimSpace(f.ToolName)
	f.Decision = strings.TrimSpace(f.Decision)
	if f.Decision != "" {
		switch f.Decision {
		case model.DecisionPending, model.DecisionApprove, model.DecisionReject:
		default:
			return nil, 0, fmt.Errorf("%w: unsupported proposal decision %q", errs.ErrInvalid, f.Decision)
		}
	}
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	items, err := s.proposals.ListMutatingProposals(ctx, f)
	if err != nil {
		return nil, 0, fmt.Errorf("aiops service: list mutating proposals: %w", err)
	}
	countFilter := f
	countFilter.Limit = 0
	countFilter.Offset = 0
	total, err := s.proposals.CountMutatingProposals(ctx, countFilter)
	if err != nil {
		return nil, 0, fmt.Errorf("aiops service: count mutating proposals: %w", err)
	}
	return items, total, nil
}

// CreateSessionInput bundles the optional fields CreateSession accepts so
// the signature stays additive (callers don't break when a new field
// like RelatedIncidentID lands).
type CreateSessionInput struct {
	ContextWindow   int
	ReasoningEffort *string
	PageContext     *model.PageContext
	APMSource       *model.APMSourceTarget

	Title             string
	Scope             []string
	RelatedIncidentID *uint64
	Provider          string
	Model             string
	// AgentID pins the session to a chatruntime persona (general-purpose
	// / incident-investigator / reviewer / user-defined). The persona's
	// SystemPrompt + filtered ToolBag take effect on every Handle() call
	// for this session. Empty = use the global coordinator default.
	// Stale agent names (deleted persona) silently fall back to default
	// at run time — see runtime.go::Handle.
	AgentID string
}

// WithAPMSourceResolver is configured at startup.
func (s *Service) WithAPMSourceResolver(resolver APMSourceResolver) { s.apmSource = resolver }

func (s *Service) SetPageIncidentCheck(check func(context.Context, Caller, uint64) error) {
	s.checkPageIncident = check
}

func (s *Service) validatePageIncident(ctx context.Context, caller Caller, page *model.PageContext, related *uint64) error {
	if page == nil {
		return nil
	}
	id, ok := page.Fields["incident_id"]
	if !ok {
		return nil
	}
	if related == nil || *related == 0 || id != fmt.Sprint(*related) {
		return fmt.Errorf("%w: inconsistent incident reference", errs.ErrInvalid)
	}
	if s.checkPageIncident == nil {
		return errs.ErrNotWiredYet
	}
	return s.checkPageIncident(ctx, caller, *related)
}

// CreateSession opens a new chat session for the caller.
func (s *Service) CreateSession(ctx context.Context, caller Caller, in CreateSessionInput) (*model.Session, error) {
	if err := in.PageContext.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", errs.ErrInvalid, err)
	}
	if err := s.validatePageIncident(ctx, caller, in.PageContext, in.RelatedIncidentID); err != nil {
		return nil, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = "Untitled"
	}
	provider, selectedModel := strings.TrimSpace(in.Provider), strings.TrimSpace(in.Model)
	if (provider == "") != (selectedModel == "") {
		return nil, fmt.Errorf("%w: provider and model must be supplied together", errs.ErrInvalid)
	}
	effort := ""
	if s.modelCatalog != nil {
		if provider == "" {
			provider, selectedModel = s.modelCatalog.Default()
		}
		if in.ReasoningEffort == nil {

			for _, entry := range s.modelProviders(ctx) {
				if entry.ID == provider {
					effort = entry.DefaultEffort(selectedModel)
					break
				}
			}
		}
	}
	if in.ReasoningEffort != nil {
		effort = *in.ReasoningEffort
	}
	if err := s.validateReasoningEffort(ctx, provider, selectedModel, effort); err != nil {
		return nil, fmt.Errorf("%w: %v", errs.ErrInvalid, err)
	}
	version, err := s.SessionVersion(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.validateWindow(ctx, string(version), provider, selectedModel, in.ContextWindow); err != nil {
		return nil, err
	}
	sess := &model.Session{
		ContextWindow:     in.ContextWindow,
		ReasoningEffort:   effort,
		RuntimeVersion:    string(version),
		UserID:            caller.UserID,
		Title:             title,
		RelatedIncidentID: in.RelatedIncidentID,
		PageContext:       in.PageContext,
		Initiator:         model.SessionInitiatorUser,
		Audience:          model.SessionAudienceUser,
		CreatedAt:         time.Now().UTC(),
		UpdatedAt:         time.Now().UTC(),
	}
	if in.APMSource != nil {
		if s.apmSource == nil {
			return nil, fmt.Errorf("%w: APM source resolver unavailable", errs.ErrInvalid)
		}
		sess.APMSource = s.apmSource.ResolveAPMSource(ctx, *in.APMSource)
		if sess.APMSource == nil {
			return nil, fmt.Errorf("%w: APM source resolution returned no scope", errs.ErrInvalid)
		}
	}
	if in.AgentID != "" {
		ag := in.AgentID
		sess.AgentID = &ag
	}
	if provider != "" {
		sess.Provider = &provider
		sess.Model = &selectedModel
	}
	if len(in.Scope) > 0 {
		b, err := json.Marshal(in.Scope)
		if err != nil {
			return nil, fmt.Errorf("%w: scope marshal: %v", errs.ErrInvalid, err)
		}
		scopeStr := string(b)
		sess.ScopeJSON = &scopeStr
	}
	if err := s.sessions.CreateSession(ctx, sess); err != nil {
		return nil, fmt.Errorf("aiops service: create session: %w", err)
	}
	return sess, nil
}

// ListSessions returns the caller's sessions. When relatedIncidentID is
// non-nil only sessions linked to that incident are returned (used by
// the IncidentDetail page's agent-timeline panel). Admins see only
// their own — an explicit /v1/chat/sessions?all=1 can be added later.
func (s *Service) ListSessions(ctx context.Context, caller Caller, limit, offset int, relatedIncidentID *uint64) ([]*model.Session, error) {
	return s.sessions.ListSessions(ctx, caller.UserID, limit, offset, relatedIncidentID)
}

// GetSession returns a session if the caller owns it (or is admin); else
// ErrNotFound.
func (s *Service) GetSession(ctx context.Context, caller Caller, sessionID string) (*model.Session, error) {
	sess, err := s.sessions.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if !caller.IsAdmin() && sess.UserID != caller.UserID {
		return nil, errs.ErrNotFound
	}
	return sess, nil
}

// ListMessages returns all messages in a session the caller can see.
func (s *Service) ListMessages(ctx context.Context, caller Caller, sessionID string) ([]*model.Message, error) {
	if _, err := s.GetSession(ctx, caller, sessionID); err != nil {
		return nil, err
	}
	return s.listMessageMetadata(ctx, sessionID)
}

func (s *Service) listMessageMetadata(ctx context.Context, sessionID string) ([]*model.Message, error) {
	if reader, ok := s.sessions.(interface {
		ListMessageMetadata(context.Context, string) ([]*model.Message, error)
	}); ok {
		return reader.ListMessageMetadata(ctx, sessionID)
	}
	return s.sessions.ListMessages(ctx, sessionID, 0)
}

// CloseSession soft-closes a session (sets closed_at). Reserved for
// callers that want to keep the row around for audit; the user-facing
// HTTP DELETE goes through DeleteSession instead.
func (s *Service) CloseSession(ctx context.Context, caller Caller, sessionID string) error {
	if _, err := s.GetSession(ctx, caller, sessionID); err != nil {
		return err
	}
	return s.sessions.CloseSession(ctx, sessionID)
}

// DeleteSession hard-deletes a session (and every message / tool_call
// hanging off it) after enforcing ownership. Non-owners get ErrNotFound.
func (s *Service) DeleteSession(ctx context.Context, caller Caller, sessionID string) error {
	if _, err := s.GetSession(ctx, caller, sessionID); err != nil {
		return err
	}
	return s.sessions.DeleteSession(ctx, sessionID)
}

// RenameSession updates a session title after enforcing ownership.
// Empty title is rejected (we don't allow blanking the chip out from
// under the sidebar list); over-long titles are trimmed to 256 chars
// to fit the column. Non-owners get ErrNotFound.
func (s *Service) RenameSession(ctx context.Context, caller Caller, sessionID string, title string) error {
	if _, err := s.GetSession(ctx, caller, sessionID); err != nil {
		return err
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return fmt.Errorf("%w: title required", errs.ErrInvalid)
	}
	if len(title) > 256 {
		title = title[:256]
	}
	return s.sessions.RenameSession(ctx, sessionID, title)
}

// UpdateSessionModel changes the persisted LLM route for one owned session.
// Provider/model form a pair; accepting only one would create an ambiguous
// route and could send a model slug to the wrong upstream.
func (s *Service) UpdateSessionModel(ctx context.Context, caller Caller, sessionID string, provider string, selectedModel string, reasoningEffort string, window ...int) error {
	sess, err := s.GetSession(ctx, caller, sessionID)
	if err != nil {
		return err
	}
	provider = strings.TrimSpace(provider)
	selectedModel = strings.TrimSpace(selectedModel)
	if (provider == "") != (selectedModel == "") {
		return fmt.Errorf("%w: provider and model must be supplied together", errs.ErrInvalid)
	}
	if err := s.validateReasoningEffort(ctx, provider, selectedModel, reasoningEffort); err != nil {
		return fmt.Errorf("%w: %v", errs.ErrInvalid, err)
	}
	if len(window) > 0 {
		if err := s.validateWindow(ctx, sess.RuntimeVersion, provider, selectedModel, window[0]); err != nil {
			return err
		}
	}
	return s.sessions.UpdateSessionModel(ctx, sessionID, provider, selectedModel, reasoningEffort, window...)
}

// PostMessage runs one user turn through the agent and returns the final
// assistant Reply. This is a blocking call — the full OpenAI loop plus any
// tunnel dispatches complete before returning. The agent itself re-checks
// ownership; to support admin-bypass we resolve the owning user_id here
// and pass it in.
func (s *Service) PostMessage(ctx context.Context, caller Caller, sessionID string, content string) (*chatprotocol.Reply, error) {
	return s.PostMessageWithOpts(ctx, caller, sessionID, content, chatprotocol.RunOptions{})
}

// PostMessageWithOpts is the override-aware sibling of PostMessage. Per-
// call provider/model + mentions flow into the agent unchanged.
func (s *Service) PostMessageWithOpts(ctx context.Context, caller Caller, sessionID string, content string, opts chatprotocol.RunOptions) (*chatprotocol.Reply, error) {
	return s.runChat(ctx, caller, sessionID, content, nil, opts)
}

// PostMessageStream is the SSE variant of PostMessage. emit fires once per
// agent phase (assistant turn / tool start / tool end / done); the final
// Reply (or error) is still returned so the handler can decide whether to
// emit a trailing SSE error event.
func (s *Service) PostMessageStream(ctx context.Context, caller Caller, sessionID string, content string, emit chatprotocol.Emit) (*chatprotocol.Reply, error) {
	return s.PostMessageStreamWithOpts(ctx, caller, sessionID, content, emit, chatprotocol.RunOptions{})
}

// PostMessageStreamWithOpts streams agent events while honouring per-call
// provider/model + mention overrides. Empty opts behaves identically to
// PostMessageStream.
func (s *Service) PostMessageStreamWithOpts(ctx context.Context, caller Caller, sessionID string, content string, emit chatprotocol.Emit, opts chatprotocol.RunOptions) (*chatprotocol.Reply, error) {
	return s.runChat(ctx, caller, sessionID, content, emit, opts)
}

// TurnRejectedError means the runtime never received the user message.
type TurnRejectedError struct{ error }

func (e *TurnRejectedError) Unwrap() error { return e.error }

// runChat 是聊天请求的统一入口，完成鉴权、取消管理后调用 Graph runtime。
func (s *Service) runChat(ctx context.Context, caller Caller, sessionID string, content string, emit chatprotocol.Emit, opts chatprotocol.RunOptions) (*chatprotocol.Reply, error) {
	content = strings.TrimSpace(content)
	if content == "" && len(opts.Attachments) == 0 {
		return nil, &TurnRejectedError{fmt.Errorf("%w: content required", errs.ErrInvalid)}
	}
	sess, err := s.GetSession(ctx, caller, sessionID)
	if err != nil {
		return nil, &TurnRejectedError{err}
	}
	if err := s.validatePageIncident(ctx, caller, sess.PageContext, sess.RelatedIncidentID); err != nil {
		return nil, &TurnRejectedError{err}
	}
	if len(opts.Attachments) > 0 {
		if s.attachments == nil {
			return nil, &TurnRejectedError{errs.ErrNotWiredYet}
		}
		ids := make([]string, 0, len(opts.Attachments))
		for _, attachment := range opts.Attachments {
			ids = append(ids, attachment.ID)
		}
		resolved, resolveErr := s.attachments.ResolveAttachments(ctx, sessionID, ids, caller.UserID, caller.IsAdmin())
		if resolveErr != nil {
			return nil, &TurnRejectedError{resolveErr}
		}
		var total int64
		for _, attachment := range resolved {
			total += attachment.Size
		}
		if total > 20<<20 {
			return nil, &TurnRejectedError{fmt.Errorf("%w: image attachments exceed 20 MiB", errs.ErrInvalid)}
		}
		opts.Attachments = resolved
	}
	// Per-request overrides win; otherwise use the durable session route.
	// Empty legacy session fields deliberately fall through to the router's
	// deployment-wide default.
	opts = resolveSessionRunOptions(sess, opts)
	if opts.ReasoningEffort != nil {
		if err := s.validateReasoningEffort(ctx, opts.Provider, opts.Model, *opts.ReasoningEffort); err != nil {
			return nil, &TurnRejectedError{fmt.Errorf("%w: %v", errs.ErrInvalid, err)}
		}
	}
	if sess.RuntimeVersion != string(chatruntime.V3) {
		if err := s.validateImageContext(ctx, sessionID, &opts); err != nil {
			return nil, &TurnRejectedError{err}
		}
	}

	// HLD-021: detach the chat turn from the HTTP request lifecycle. A turn now
	// routinely blocks for minutes inside cloud_bash waiting on a human
	// approval; without this a browser refresh / SSE drop cancels the request
	// ctx and kills the whole in-flight turn (pending approval orphaned, no
	// continuation). WithoutCancel keeps the request's values (auth/tenant/
	// emit) but severs cancellation, so the turn runs to completion and
	// persists regardless of the client connection. Per-tool timeouts + eino
	// max-steps still bound the work. SSE writes to a dead connection are
	// swallowed by writeSSE. An EXPLICIT stop is wired just below.
	ctx = context.WithoutCancel(ctx)

	// ...but make the detached turn explicitly cancellable so a user "stop"
	// (Esc → StopSession) can interrupt it. Register under the session id;
	// unregister on return (guarding against a newer turn having replaced us).
	ctx, cancel := context.WithCancel(ctx)
	s.registerCancel(sess.ID, cancel)
	defer s.unregisterCancel(sess.ID, cancel)

	if s.runtime == nil {
		return nil, &TurnRejectedError{fmt.Errorf("chat runtime unavailable: %w", errs.ErrNotWiredYet)}
	}
	return s.runGraph(ctx, sess, content, emit, opts)
}

func (s *Service) validateImageContext(ctx context.Context, sessionID string, opts *chatprotocol.RunOptions) error {
	var total int64
	for _, attachment := range opts.Attachments {
		total += attachment.Size
	}
	history, err := s.listMessageMetadata(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, message := range history {
		for _, attachment := range message.Attachments {
			total += attachment.Size
		}
	}
	if total > 20<<20 {
		return fmt.Errorf("%w: image context exceeds 20 MiB; start a new conversation", errs.ErrInvalid)
	}
	// Image capability is intentionally delegated to the selected upstream
	// model. OpenAI-compatible model catalogs do not expose a standard,
	// reliable vision-capability flag, so requiring an administrator-maintained
	// allowlist creates false negatives. Unsupported models return their native
	// error while Ongrid continues to enforce attachment safety and size limits.
	return nil
}

func resolveSessionRunOptions(sess *model.Session, opts chatprotocol.RunOptions) chatprotocol.RunOptions {
	if sess == nil {
		return opts
	}
	if strings.TrimSpace(opts.Provider) == "" && sess.Provider != nil {
		opts.Provider = strings.TrimSpace(*sess.Provider)
	}
	if strings.TrimSpace(opts.Model) == "" && sess.Model != nil {
		opts.Model = strings.TrimSpace(*sess.Model)
	}
	if opts.ReasoningEffort == nil && sess.Provider != nil && sess.Model != nil && opts.Provider == *sess.Provider && opts.Model == *sess.Model {
		effort := sess.ReasoningEffort
		opts.ReasoningEffort = &effort
	}
	return opts
}

// registerCancel records the in-flight turn's cancel under its session id. If
// a previous turn for the same session is somehow still registered (shouldn't
// happen — the SPA serializes turns per session), cancel it first so we never
// leak a turn.
func (s *Service) registerCancel(sessionID string, cancel context.CancelFunc) {
	s.cancelMu.Lock()
	if prev, ok := s.cancels[sessionID]; ok {
		prev()
	}
	s.cancels[sessionID] = cancel
	s.cancelMu.Unlock()
}

// unregisterCancel removes the mapping on turn completion — but only if it is
// still ours. A newer turn (or a StopSession that already fired) may have
// replaced/cleared the entry; comparing by pointer avoids clobbering it.
func (s *Service) unregisterCancel(sessionID string, cancel context.CancelFunc) {
	s.cancelMu.Lock()
	if cur, ok := s.cancels[sessionID]; ok && sameCancel(cur, cancel) {
		delete(s.cancels, sessionID)
	}
	s.cancelMu.Unlock()
}

// StopSession interrupts the session's in-flight turn (user pressed Esc). The
// caller must own the session. Returns whether a turn was actually running.
// The cancelled turn's cloud_bash wait / LLM call / tool loop unwinds via
// ctx, the graph soft-fails, and the partial state still persists.
func (s *Service) StopSession(ctx context.Context, caller Caller, sessionID string) (bool, error) {
	if _, err := s.GetSession(ctx, caller, sessionID); err != nil {
		return false, err
	}
	s.cancelMu.Lock()
	cancel, ok := s.cancels[sessionID]
	if ok {
		delete(s.cancels, sessionID)
	}
	s.cancelMu.Unlock()
	if !ok {
		return false, nil
	}
	cancel()
	return true, nil
}

// sameCancel compares two CancelFunc values by identity. Funcs aren't
// comparable with ==, so compare their reflect pointers.
func sameCancel(a, b context.CancelFunc) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

// runGraph dispatches the request through chatruntime.Runtime. The
// chatprotocol.Reply translation back happens here so the HTTP layer's DTO
// stays kernel-agnostic. SSE frames are translated through a closure
// that maps chatruntime events back to chatprotocol.Event so the existing
// http.go writeSSE path reuses unchanged.
func (s *Service) runGraph(ctx context.Context, sess *model.Session, content string, emit chatprotocol.Emit, opts chatprotocol.RunOptions) (*chatprotocol.Reply, error) {
	var graphEmit chatruntime.Emit
	if emit != nil {
		graphEmit = func(ev chatruntime.Event) {
			emit(translateRuntimeEvent(ev))
		}
	}

	mentions := translateMentionsToRuntime(opts.Mentions)
	// Pull the caller's role from the request context (set by the auth
	// middleware). Empty when the call originates from a background
	// scheduler (no JWT) — runtime treats that as non-viewer (full tools).
	role := ""
	if t, ok := tenantctx.From(ctx); ok {
		role = t.Role
	}
	req := &chatruntime.Request{
		SessionID:        sess.ID,
		UserID:           sess.UserID,
		Role:             role,
		UserText:         content,
		Mentions:         mentions,
		Provider:         opts.Provider,
		Model:            opts.Model,
		WebSearchEnabled: opts.WebSearchEnabled,
		Locale:           opts.Locale,
		Attachments:      opts.Attachments,
		Emit:             graphEmit,
	}
	if opts.ReasoningEffort != nil {
		req.ReasoningEffort = *opts.ReasoningEffort
	}
	reply, err := s.runtime.Handle(ctx, req)
	if err != nil {
		return nil, err
	}
	return runtimeReplyToAgentReply(reply), nil
}

// translateRuntimeEvent maps a chatruntime.Event into the legacy
// chatprotocol.Event shape so the SSE handler can keep its existing
// switch-on-Type code path untouched. Frame names stay byte-equal.
func translateRuntimeEvent(ev chatruntime.Event) chatprotocol.Event {
	out := chatprotocol.Event{Type: chatprotocol.EventType(ev.Type), ContextUsage: ev.ContextUsage, Progress: ev.Progress}
	if ev.Assistant != nil {
		out.Assistant = &chatprotocol.AssistantEvent{
			Iteration:        ev.Assistant.Iteration,
			MessageID:        ev.Assistant.MessageID,
			Content:          ev.Assistant.Content,
			CreatedAt:        ev.Assistant.CreatedAt,
			PendingToolCalls: ev.Assistant.PendingToolCalls,
		}
	}
	if ev.Tool != nil {
		out.Tool = &chatprotocol.ToolEvent{
			ToolCallID: ev.Tool.ToolCallID,
			Name:       ev.Tool.Name,
			DeviceID:   ev.Tool.DeviceID,
			Status:     ev.Tool.Status,
			StartedAt:  ev.Tool.StartedAt,
			EndedAt:    ev.Tool.EndedAt,
			DurationMs: ev.Tool.DurationMs,
			Error:      ev.Tool.Error,
			ArgsJSON:   ev.Tool.ArgsJSON,
			ResultJSON: ev.Tool.ResultJSON,
		}
	}
	if ev.Done != nil {
		out.Done = runtimeReplyToAgentReply(ev.Done)
	}
	if ev.Notification != nil {
		out.Notification = &chatprotocol.TaskNotificationEvent{
			TaskID:  ev.Notification.TaskID,
			Status:  string(ev.Notification.Status),
			Summary: ev.Notification.Summary,
			Result:  ev.Notification.Result,
			Err:     ev.Notification.Err,
			Usage:   ev.Notification.Usage,
		}
	}
	if ev.Approval != nil {
		out.Approval = &chatprotocol.ApprovalPendingEvent{
			ApprovalID:  ev.Approval.ApprovalID,
			ToolCallID:  ev.Approval.ToolCallID,
			Kind:        ev.Approval.Kind,
			ToolName:    ev.Approval.ToolName,
			Command:     ev.Approval.Command,
			Credentials: ev.Approval.Credentials,
		}
	}
	return out
}

// translateMentionsToRuntime copies the shared chatprotocol.Mention shape
// into the chatruntime.Mention shape. One alloc per turn — fine.
func translateMentionsToRuntime(in []chatprotocol.Mention) []chatruntime.Mention {
	if len(in) == 0 {
		return nil
	}
	out := make([]chatruntime.Mention, 0, len(in))
	for _, m := range in {
		out = append(out, chatruntime.Mention{Type: m.Type, ID: m.ID, Label: m.Label})
	}
	return out
}

// runtimeReplyToAgentReply translates the graph kernel's Reply back
// into the shared chatprotocol.Reply shape so the HTTP handler's DTO
// transformer (toPostMessageResp) doesn't care which kernel produced
// the answer.
func runtimeReplyToAgentReply(r *chatruntime.Reply) *chatprotocol.Reply {
	if r == nil {
		return nil
	}
	return &chatprotocol.Reply{
		Message:    r.Message,
		Usage:      r.Usage,
		Iterations: r.Iterations,
		ToolCalls:  r.ToolCalls,
	}
}

// UsageToday returns the cluster-global daily token rollup. Any
// authenticated caller may invoke it; the handler is responsible for
// requiring auth upstream.
func (s *Service) UsageToday(ctx context.Context) (*biz.DailyUsage, error) {
	return s.usage.Today(ctx)
}

func (s *Service) SessionVersion(ctx context.Context) (chatruntime.Version, error) {
	if selector, ok := s.runtime.(interface {
		SessionVersion(context.Context) (chatruntime.Version, error)
	}); ok {
		return selector.SessionVersion(ctx)
	}
	return chatruntime.V3, nil
}
