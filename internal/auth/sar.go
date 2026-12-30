package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/milo-os/assistant/internal/credentialpolicy"
	"github.com/milo-os/assistant/internal/version"
)

// Defaults for [SARConfig]. The resourceAttributes triple models the question
// "may this subject start assistant work in this project?" — a create on the
// assistant's conversations resource, scoped to the project's namespace. All
// three are overridable so a deployment can retune the check without a code
// change (the service-shell workstream sets them from config).
const (
	DefaultSARGroup    = "assistant.miloapis.com"
	DefaultSARResource = "conversations"
	DefaultSARVerb     = "create"

	// The question [Authorizer.AuthorizeConversationRead] asks: the permission
	// the aggregated apiserver's messages endpoint is gated on. It is not
	// overridable, so retuning the check above never loosens this one.
	readSARGroup       = "assistant.miloapis.com"
	readSARResource    = "conversations"
	readSARSubresource = "messages"
	readSARVerb        = "get"

	// DefaultSARTimeout bounds a single SAR round-trip. A hung control plane
	// must fail closed (deny), never stall a request indefinitely.
	DefaultSARTimeout = 5 * time.Second

	// DefaultSARCacheTTL is how long an ALLOW decision is reused before the
	// next control-plane round-trip. Kept short: a revoked user keeps access
	// for at most this window (acceptable staleness), while a JUST-granted user
	// is never locked out — denies are never cached, so the very next request
	// re-checks and permits immediately.
	DefaultSARCacheTTL = 60 * time.Second

	// maxSARCacheEntries bounds cache memory. On overflow, expired entries are
	// swept first, then one live entry is evicted to make room.
	maxSARCacheEntries = 4096

	// Parent-context keys — how the scope is actually decided today. Milo's
	// OpenFGA authorizer reads them rather than the request path or the
	// namespace: its
	// extractParentContext reads them off the subject's extra, and a review
	// without all three falls through to cluster scope, where a project-scoped
	// resource is denied no matter what has been granted.
	// (milo-os/openfga-provider internal/webhook/subjectaccessreview_authorizer.go)
	parentAPIGroupExtraKey = "iam.miloapis.com/parent-api-group"
	parentKindExtraKey     = "iam.miloapis.com/parent-type"
	parentNameExtraKey     = "iam.miloapis.com/parent-name"

	// projectAPIGroup and projectKind name the parent a conversation lives
	// under: the review always asks about one project.
	projectAPIGroup = "resourcemanager.miloapis.com"
	projectKind     = "Project"

	// sarPath is the SubjectAccessReview endpoint, relative to the project
	// control plane it is addressed to.
	sarPath = "/apis/authorization.k8s.io/v1/subjectaccessreviews"

	// projectControlPlanePath addresses the review to one project's control
	// plane. %s is the project name.
	//
	// Today the scope is decided by the parent-context extra below, not by this
	// path — a review posted here without that extra is still answered at
	// cluster scope. Keep the path anyway: addressing the project's own control
	// plane is the end state this should converge on, and the extra keys are
	// the mechanism that currently carries the same fact in-band. If Milo ever
	// derives scope from the path, the extra becomes redundant, not the other
	// way round.
	projectControlPlanePath = "/apis/resourcemanager.miloapis.com/v1alpha1/projects/%s/control-plane"
)

// sarEndpoint returns the URL a review for projectName must be POSTed to.
//
// Always project-scoped: the assistant only ever asks whether a subject may act
// in a specific project, and Milo decides that at the project's control plane.
func sarEndpoint(baseURL, projectName string) string {
	return ProjectControlPlaneURL(baseURL, projectName) + sarPath
}

// ProjectControlPlaneURL returns baseURL addressed at projectName's own control
// plane — the prefix every project-scoped call to Milo hangs off.
//
// Exported for the CRD capability source, which appends the CapabilityBinding
// LIST path to it. A project is a VIRTUAL control plane, not a namespace in the
// assistant's cluster, so a caller that addresses baseURL directly (or watches
// kubernetes.default.svc) observes zero objects forever rather than failing;
// sharing this one constructor is what keeps a second consumer from inventing
// that silent mistake.
func ProjectControlPlaneURL(baseURL, projectName string) string {
	return strings.TrimRight(baseURL, "/") +
		fmt.Sprintf(projectControlPlanePath, url.PathEscape(projectName))
}

// SubjectAccessReview is the minimal authorization.k8s.io/v1 SubjectAccessReview
// wire shape the assistant POSTs and reads back. Only the fields the assistant
// sets or inspects are modeled — the apiserver ignores unknown request fields
// and we ignore unknown response fields — so this stays a small typed contract
// with no k8s.io/client-go dependency.
type SubjectAccessReview struct {
	APIVersion string                     `json:"apiVersion"`
	Kind       string                     `json:"kind"`
	Spec       SubjectAccessReviewSpec    `json:"spec"`
	Status     *SubjectAccessReviewStatus `json:"status,omitempty"`
}

// SubjectAccessReviewSpec is the review request: who (User) may do what
// (ResourceAttributes).
type SubjectAccessReviewSpec struct {
	ResourceAttributes *ResourceAttributes `json:"resourceAttributes,omitempty"`
	// User is the subject under review — the authenticated principal, NOT the
	// assistant's own identity (that is the client certificate on the HTTP
	// call).
	User string `json:"user,omitempty"`
	// UID and Groups complete the subject's identity. Milo binds policy to a
	// user's ID rather than to the username string, so omitting UID makes an
	// otherwise-valid grant evaluate as "not allowed".
	UID    string   `json:"uid,omitempty"`
	Groups []string `json:"groups,omitempty"`
	// Extra carries the parent-resource context that tells Milo which scope to
	// evaluate the review in. See parentExtra.
	Extra map[string][]string `json:"extra,omitempty"`
}

// ResourceAttributes scopes the access check to a specific verb/group/resource
// in a namespace (the project's scope).
type ResourceAttributes struct {
	Namespace   string `json:"namespace,omitempty"`
	Verb        string `json:"verb,omitempty"`
	Group       string `json:"group,omitempty"`
	Resource    string `json:"resource,omitempty"`
	Subresource string `json:"subresource,omitempty"`
	Name        string `json:"name,omitempty"`
}

// SubjectAccessReviewStatus is the decision the apiserver (via Milo's
// OpenFGA-backed authorization webhook) returns.
type SubjectAccessReviewStatus struct {
	Allowed         bool   `json:"allowed"`
	Denied          bool   `json:"denied,omitempty"`
	Reason          string `json:"reason,omitempty"`
	EvaluationError string `json:"evaluationError,omitempty"`
}

// SubjectAccessReviewer issues one SubjectAccessReview and returns its status.
// The default implementation POSTs to the control plane; tests inject a fake so
// no live cluster is needed. A non-nil error means the review could NOT be
// decided (transport, timeout, non-2xx, decode) — the authorizer treats that as
// a deny (fail closed).
type SubjectAccessReviewer interface {
	Review(ctx context.Context, review *SubjectAccessReview) (*SubjectAccessReviewStatus, error)
}

// SARConfig configures [NewSubjectAccessReviewAuthorizer]. In production the
// service-shell workstream builds it from the in-cluster rest config
// (APIURL from KUBERNETES_SERVICE_HOST/PORT, BearerToken and CACert from the
// mounted service-account); tests inject a Reviewer and leave the rest zero.
type SARConfig struct {
	// APIURL is the control-plane API base URL the SAR is POSTed to
	// (e.g. https://kubernetes.default.svc). Required unless Reviewer is set.
	APIURL string
	// BearerToken is the ASSISTANT's own service-account token, sent as the
	// Authorization header so the apiserver authenticates the caller. This is
	// distinct from the User in the SAR body (the principal under review).
	// Ignored when Reviewer is injected.
	BearerToken string
	// CACert is the PEM-encoded apiserver CA bundle. Empty falls back to the
	// system roots. Ignored when Reviewer is injected.
	CACert []byte
	// ClientCert/ClientKey are the PEM-encoded client certificate the assistant
	// presents to identify ITSELF to the control plane, as an alternative to
	// BearerToken. Both or neither. Ignored when Reviewer is injected.
	ClientCert []byte
	ClientKey  []byte

	// Group, Resource, Verb are the resourceAttributes the SAR asks about.
	// Empty fields fall back to the Default* constants.
	Group    string
	Resource string
	Verb     string

	// Timeout bounds a single SAR round-trip. Zero uses DefaultSARTimeout.
	Timeout time.Duration
	// CacheTTL bounds how long an ALLOW is reused. Zero uses DefaultSARCacheTTL;
	// a negative value disables the cache (every request round-trips).
	CacheTTL time.Duration

	// AllowInsecureCredentialForwarding is the dev-only escape hatch. The SAR
	// call authenticates with the assistant's own credential, so a plaintext
	// APIURL is refused before the request is sent unless this is true.
	AllowInsecureCredentialForwarding bool

	// Logger records refused reviews. Optional.
	Logger *slog.Logger

	// Reviewer overrides the default HTTP reviewer — tests inject a fake.
	Reviewer SubjectAccessReviewer
	// now overrides the clock (tests). Nil uses time.Now.
	now func() time.Time
}

// sarAuthorizer is the production [Authorizer]: instead of trusting the grants a
// credential carries (that is [ClaimsAuthorizer]), it issues a
// SubjectAccessReview against the Milo control plane and permits only on an
// explicit allow. It FAILS CLOSED — any error, timeout, missing status, or
// non-allow response yields a 403.
type sarAuthorizer struct {
	reviewer SubjectAccessReviewer
	group    string
	resource string
	verb     string
	timeout  time.Duration
	cache    *allowCache
	now      func() time.Time
	// logger records why a review was refused. A fail-closed authorizer that
	// says only "not allowed" is undebuggable: a missing grant, a subject the
	// control plane could not match, and an authorizer error all present
	// identically to the caller. Nil is tolerated (tests).
	logger *slog.Logger
}

// NewSubjectAccessReviewAuthorizer builds the production SAR-based [Authorizer].
// It returns an error only on misconfiguration (no Reviewer and no APIURL); once
// constructed it never fails open — AuthorizeProject denies on any SAR failure.
func NewSubjectAccessReviewAuthorizer(cfg SARConfig) (Authorizer, error) {
	reviewer := cfg.Reviewer
	if reviewer == nil {
		if strings.TrimSpace(cfg.APIURL) == "" {
			return nil, errors.New("auth: SARConfig requires APIURL (or an injected Reviewer)")
		}
		r, err := newHTTPReviewer(cfg)
		if err != nil {
			return nil, err
		}
		reviewer = r
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultSARTimeout
	}
	ttl := cfg.CacheTTL
	if ttl == 0 {
		ttl = DefaultSARCacheTTL
	}
	now := cfg.now
	if now == nil {
		now = time.Now
	}

	return &sarAuthorizer{
		reviewer: reviewer,
		group:    firstNonEmpty(cfg.Group, DefaultSARGroup),
		resource: firstNonEmpty(cfg.Resource, DefaultSARResource),
		verb:     firstNonEmpty(cfg.Verb, DefaultSARVerb),
		timeout:  timeout,
		cache:    newAllowCache(ttl, maxSARCacheEntries),
		now:      now,
		logger:   cfg.Logger,
	}, nil
}

// AuthorizeProject issues (or reuses a cached) SubjectAccessReview for principal
// against projectName. It returns nil on an explicit allow and a 403 [*Error]
// on any deny — including every failure mode (empty subject, SAR error,
// timeout, missing/negative status), so the control plane is authoritative and
// the assistant never permits on doubt.
func (a *sarAuthorizer) AuthorizeProject(ctx context.Context, principal Principal, projectName string) error {
	return a.authorize(ctx, principal, ResourceAttributes{
		Namespace: projectName, Verb: a.verb, Group: a.group, Resource: a.resource,
	})
}

// AuthorizeConversationRead is [sarAuthorizer.AuthorizeProject] for reading
// messages, and fails closed the same way.
func (a *sarAuthorizer) AuthorizeConversationRead(ctx context.Context, principal Principal, projectName string) error {
	return a.authorize(ctx, principal, ResourceAttributes{
		Namespace: projectName, Verb: readSARVerb, Group: readSARGroup,
		Resource: readSARResource, Subresource: readSARSubresource,
	})
}

// authorize asks one question about principal. attrs.Namespace is the project.
func (a *sarAuthorizer) authorize(ctx context.Context, principal Principal, attrs ResourceAttributes) error {
	projectName := attrs.Namespace
	if principal.Subject == "" {
		return Unauthorized("SubjectAccessReview requires a subject; token carried none")
	}

	// UID participates in the key: two principals must never share a cached
	// decision just because they present the same username. So does the whole
	// question: an allowed create must never answer for a read.
	key := strings.Join([]string{
		principal.Subject, principal.UID, projectName,
		attrs.Group, attrs.Resource, attrs.Subresource, attrs.Verb,
	}, "\x00")
	if a.cache.allowed(key, a.now()) {
		return nil
	}

	review := &SubjectAccessReview{
		APIVersion: "authorization.k8s.io/v1",
		Kind:       "SubjectAccessReview",
		Spec: SubjectAccessReviewSpec{
			User:               principal.Subject,
			UID:                principal.UID,
			Groups:             principal.Groups,
			Extra:              parentExtra(principal.Extra, projectName),
			ResourceAttributes: &attrs,
		},
	}

	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	status, err := a.reviewer.Review(ctx, review)
	if err != nil {
		// Transport, timeout, non-2xx, or decode failure — the decision is
		// unknown, so deny. Never fail open.
		return Unauthorized(fmt.Sprintf("SubjectAccessReview failed for project %q: %v", projectName, err))
	}
	// Permit ONLY on an explicit, undenied allow. A nil status, allowed=false,
	// or an explicit denied all fail closed.
	if status == nil || !status.Allowed || status.Denied {
		if a.logger != nil {
			// Everything needed to tell a missing grant apart from a subject
			// the control plane could not resolve. No token or credential is
			// logged — only the identity the control plane itself returned.
			a.logger.Warn("authz.sar.denied",
				"subject", principal.Subject,
				"uid", principal.UID,
				"groups", principal.Groups,
				"project", projectName,
				"group", attrs.Group,
				"resource", attrs.Resource,
				"subresource", attrs.Subresource,
				"verb", attrs.Verb,
				"reason", statusReason(status),
				"evaluationError", statusEvaluationError(status),
				"explicitDeny", status != nil && status.Denied,
			)
		}
		return Unauthorized(fmt.Sprintf("Subject %q is not allowed to access project %q", principal.Subject, projectName))
	}

	a.cache.store(key, a.now())
	return nil
}

// ── Default HTTP reviewer ─────────────────────────────────────

// httpReviewer POSTs the SAR to the apiserver's subjectaccessreviews endpoint.
//
// baseURL, not a precomputed endpoint: the URL depends on the project under
// review, so it is built per request from the review's own resourceAttributes.
type httpReviewer struct {
	baseURL       string
	token         string
	client        *http.Client
	logger        *slog.Logger
	allowInsecure bool
}

// newHTTPReviewer builds the reviewer from cfg's control-plane coordinates.
func newHTTPReviewer(cfg SARConfig) (*httpReviewer, error) {
	transport, err := newControlPlaneTransport(cfg.CACert, cfg.ClientCert, cfg.ClientKey)
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultSARTimeout
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &httpReviewer{
		baseURL:       cfg.APIURL,
		token:         cfg.BearerToken,
		client:        &http.Client{Transport: transport, Timeout: timeout},
		logger:        logger,
		allowInsecure: cfg.AllowInsecureCredentialForwarding,
	}, nil
}

// Review POSTs review and returns the apiserver's decided status. Any transport
// error, non-2xx status, or undecodable body is returned as an error so the
// caller fails closed.
func (r *httpReviewer) Review(ctx context.Context, review *SubjectAccessReview) (*SubjectAccessReviewStatus, error) {
	body, err := json.Marshal(review)
	if err != nil {
		return nil, fmt.Errorf("marshal SubjectAccessReview: %w", err)
	}
	var project string
	if review.Spec.ResourceAttributes != nil {
		project = review.Spec.ResourceAttributes.Namespace
	}
	endpoint := sarEndpoint(r.baseURL, project)
	if err := (credentialpolicy.Policy{AllowInsecure: r.allowInsecure}).CheckURL(endpoint); err != nil {
		r.logger.Warn("authz.sar.credential_plaintext_refused",
			"host", requestHost(endpoint), "error", err.Error())
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build SubjectAccessReview request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", version.UserAgent(version.Controller))
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read SubjectAccessReview response: %w", err)
	}
	// The apiserver returns 201 Created for a SAR POST (200 tolerated too).
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("SubjectAccessReview returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out SubjectAccessReview
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode SubjectAccessReview response: %w", err)
	}
	if r.logger != nil && (out.Status == nil || !out.Status.Allowed) {
		// The URL is the thing that decides which control plane answers, and a
		// refusal is where you need to know which one did.
		r.logger.Warn("authz.sar.endpoint", "endpoint", endpoint, "httpStatus", resp.StatusCode)
	}
	if out.Status == nil {
		return nil, errors.New("SubjectAccessReview response carried no status")
	}
	return out.Status, nil
}

// ── Allow cache ───────────────────────────────────────────────

// allowCache is a bounded, TTL'd set of ALLOW decisions keyed by
// the subject, the project and the permission asked about. Only allows are ever stored — denies are never cached, so a
// newly granted subject is re-checked (and permitted) on their very next
// request rather than being locked out for a TTL.
type allowCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	max     int
	entries map[string]time.Time // key → expiry
}

func newAllowCache(ttl time.Duration, max int) *allowCache {
	return &allowCache{ttl: ttl, max: max, entries: make(map[string]time.Time)}
}

// allowed reports whether key has an unexpired allow at now.
func (c *allowCache) allowed(key string, now time.Time) bool {
	if c == nil || c.ttl <= 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, ok := c.entries[key]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(c.entries, key)
		return false
	}
	return true
}

// store records an allow for key expiring at now+ttl, evicting to stay bounded.
func (c *allowCache) store(key string, now time.Time) {
	if c == nil || c.ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.max {
		for k, exp := range c.entries {
			if !now.Before(exp) {
				delete(c.entries, k)
			}
		}
		// Still full of live entries: drop one to make room (bounds memory).
		if len(c.entries) >= c.max {
			for k := range c.entries {
				delete(c.entries, k)
				break
			}
		}
	}
	c.entries[key] = now.Add(c.ttl)
}

func firstNonEmpty(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

// statusReason and statusEvaluationError read a possibly-nil status.
func statusReason(s *SubjectAccessReviewStatus) string {
	if s == nil {
		return ""
	}
	return s.Reason
}

func statusEvaluationError(s *SubjectAccessReviewStatus) string {
	if s == nil {
		return ""
	}
	return s.EvaluationError
}

// parentExtra builds the subject extra that scopes a review to one project.
//
// Milo reads the parent resource from the subject's extra and evaluates the
// review in that scope. All three keys are required — extractParentContext
// returns nil unless every one is present with exactly one value — and without
// them the review is answered at cluster scope, which denies a project-scoped
// resource regardless of any grant.
//
// The caller's own extra from the TokenReview is carried through underneath, so
// context the control plane attached to the identity is not silently dropped;
// the parent keys are set last because they describe the question being asked,
// not the caller.
func parentExtra(principalExtra map[string][]string, projectName string) map[string][]string {
	extra := make(map[string][]string, len(principalExtra)+3)
	for k, v := range principalExtra {
		extra[k] = v
	}
	extra[parentAPIGroupExtraKey] = []string{projectAPIGroup}
	extra[parentKindExtraKey] = []string{projectKind}
	extra[parentNameExtraKey] = []string{projectName}
	return extra
}
