// Package api is branchd's REST control plane: a thin JSON layer over the
// engine. stdlib net/http only; routes use Go 1.22 method patterns. All /v1
// routes require the bearer token; /healthz does not.
package api

import (
	"context"
	"net/http"
	"time"

	"github.com/abd-ulbasit/pgoverlay/internal/engine"
	"github.com/abd-ulbasit/pgoverlay/internal/registry"
)

// Wire types. The password in CreateSourceRequest/RefreshSourceRequest is
// used for the seed connection only: never stored, never returned. The same
// holds for restore_env.

type Source struct {
	Name      string `json:"name"`
	PGVersion string `json:"pg_version"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	User      string `json:"user"`
	Database  string `json:"database"`
	Network   string `json:"network,omitempty"`
	// Via is the seeding method: "basebackup" (pg_basebackup), "dump"
	// (pg_dump, for managed Postgres without REPLICATION privilege) or "restore"
	// (a physical backup).
	Via         string   `json:"via"`
	DumpSchemas []string `json:"dump_schemas,omitempty"`
	State       string   `json:"state"`
	Generation  int      `json:"generation"`
	CreatedAt   string   `json:"created_at"`

	// Image is the source's image override for its branches and seed
	// helpers; omitted when the default postgres:<pg_version> is used.
	Image string `json:"image,omitempty"`

	// RestoreCommand is what a via=restore source is seeded with.
	RestoreCommand string `json:"restore_command,omitempty"`
	// RestoredTo is the commit time (RFC 3339) of the last transaction a
	// via=restore source replayed; omitted when there was none.
	RestoredTo string `json:"restored_to,omitempty"`
}

type Branch struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	// Parent is the branch this one was created from (branch-from-branch);
	// "" when created directly from the source.
	Parent string `json:"parent,omitempty"`
	State  string `json:"state"`
	Host   string `json:"host"`
	Port   int    `json:"port"`
	User   string `json:"user"`
	// Password is the branch's own rotated password — present only when
	// branchd runs with --rotate-branch-credentials; otherwise the branch
	// inherits the source's credentials and the field is omitted.
	Password string `json:"password,omitempty"`
	// PasswordUnavailable is true when the branch has a rotated password that
	// branchd's at-rest key cannot decrypt (the key changed since it was
	// stored); password is then omitted. Reset the branch to mint a new one.
	PasswordUnavailable bool   `json:"password_unavailable,omitempty"`
	Database            string `json:"database"`
	// ProxyDatabase is the database param to use when connecting through the
	// wire-protocol router: dbname@branch.
	ProxyDatabase string `json:"proxy_database"`
	ExpiresAt     string `json:"expires_at,omitempty"`
	CreatedAt     string `json:"created_at"`
	// ProxyHost and ProxyPort locate the wire-protocol router, as advertised
	// by branchd's --advertise-proxy-addr (the port defaults to --pg-addr's).
	// ProxyHost is omitted when branchd knows no client-reachable name:
	// clients then use the API host. Both are absent from older servers.
	ProxyHost string `json:"proxy_host,omitempty"`
	ProxyPort int    `json:"proxy_port,omitempty"`
}

type CreateSourceRequest struct {
	Name      string `json:"name"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	User      string `json:"user"`
	Database  string `json:"database"`
	Network   string `json:"network"`
	PGVersion string `json:"pg_version"`
	Password  string `json:"password"`
	// Via selects the seeding method: "basebackup" (default), "dump" or
	// "restore" (a physical backup; no host, port or password).
	Via string `json:"via,omitempty"`
	// DumpSchemas scopes a via=dump seed to the given schemas (empty = the
	// whole database). Only valid with via=dump.
	DumpSchemas []string `json:"dump_schemas,omitempty"`
	// Image overrides the container image for the seed helpers and every
	// branch (default postgres:<pg_version>), e.g. postgis/postgis:17-3.5.
	// It must match the source's extensions, locales and libc.
	Image string `json:"image,omitempty"`
	// RestoreCommand restores a backup into $PGDATA (via=restore only).
	RestoreCommand string `json:"restore_command,omitempty"`
	// RestoreEnv is the environment of the restore command: the backup
	// repository's settings and credentials. Never stored, never returned.
	RestoreEnv map[string]string `json:"restore_env,omitempty"`
}

// CreateBranchRequest creates a branch off a source (Source) or off another
// branch (Parent) — exactly one of the two must be set.
type CreateBranchRequest struct {
	Name       string `json:"name"`
	Source     string `json:"source,omitempty"`
	Parent     string `json:"parent,omitempty"`
	TTLSeconds int    `json:"ttl_seconds"`
}

type RefreshSourceRequest struct {
	Password string `json:"password"`
	// RestoreEnv is as in CreateSourceRequest, for a via=restore source.
	RestoreEnv map[string]string `json:"restore_env,omitempty"`
}

// CreateTokenRequest mints an API token with the given name and role
// (admin|operator|viewer). The plaintext token is returned once in the
// response and never recoverable afterwards.
type CreateTokenRequest struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

// CreateTokenResponse carries the freshly minted plaintext token (shown once).
type CreateTokenResponse struct {
	Token string `json:"token"`
}

// Token is a stored token's metadata — never the plaintext or its hash.
type Token struct {
	Name      string `json:"name"`
	Role      string `json:"role"`
	CreatedAt string `json:"created_at"`
}

// MaskScript is one per-source masking statement, applied in order inside
// every new/reset branch before it is marked ready.
type MaskScript struct {
	Name string `json:"name"`
	SQL  string `json:"sql"`
}

// Transition is one entry of a branch's audit history: a recorded state change,
// its reason, the actor that caused it ("name (role)", the env-token sentinel,
// or "system:reconcile" for daemon-initiated changes), and when it happened.
type Transition struct {
	FromState string `json:"from_state"`
	ToState   string `json:"to_state"`
	Reason    string `json:"reason"`
	Actor     string `json:"actor"`
	At        string `json:"at"`
}

// Usage is the body of GET /v1/branches/{name}/usage: the branch's rw-layer
// disk usage in bytes.
type Usage struct {
	Bytes int64 `json:"bytes"`
}

// ErrorResponse is the body of every non-2xx /v1 response.
type ErrorResponse struct {
	Error string `json:"error"`
}

// Ready reports whether branchd can serve traffic: the registry is reachable
// and the container driver responds. Returns nil when ready, an error
// otherwise. branchd supplies a closure; tests inject a fake.
type Ready func(ctx context.Context) error

type Server struct {
	eng          *engine.Engine
	reg          *registry.Registry
	token        string
	metrics      http.Handler
	ready        Ready
	stuckTimeout time.Duration
	leader       *LeaderGate
	proxy        proxyEndpoint // advertised router address (SetProxyEndpoint)
	muts         *mutations
}

// New builds the API server. metricsHandler serves /metrics (promhttp over the
// metrics registry) and ready backs /readyz; both may be nil (then /metrics
// 404s and /readyz reports ready iff the handler is wired). branchd always
// passes both. stuckTimeout is the reconcile cutoff for stuck creating/
// resetting rows (0 → DefaultStuckTimeout).
func New(eng *engine.Engine, reg *registry.Registry, token string, metricsHandler http.Handler, ready Ready, stuckTimeout time.Duration) *Server {
	if stuckTimeout <= 0 {
		stuckTimeout = DefaultStuckTimeout
	}
	return &Server{
		eng: eng, reg: reg, token: token, metrics: metricsHandler, ready: ready, stuckTimeout: stuckTimeout,
		leader: newLeaderGate(), muts: newMutations(),
	}
}

// LeaderGate exposes the HA mutating-route gate so branchd's leader-election
// orchestration can flip it on gaining/losing leadership. With leader election
// off it stays leader=true (single-instance default) and is never touched.
func (s *Server) LeaderGate() *LeaderGate { return s.leader }

// DefaultStuckTimeout is the fallback cutoff for reconcile's stuck-row pass.
const DefaultStuckTimeout = 10 * time.Minute

func (s *Server) Handler() http.Handler {
	// Per-route minimum role (admin > operator > viewer). Reads are viewer;
	// branch lifecycle mutations, diff and applying reconcile are operator;
	// source and token management are admin. Every route requires at
	// least viewer (a valid token); /healthz, /readyz and /metrics sit outside
	// this mux unauthenticated.
	admin, operator, viewer := registry.RoleAdmin, registry.RoleOperator, registry.RoleViewer
	v1 := http.NewServeMux()
	// Reads use requireRole (bearer + min-role). Mutations use s.mutate /
	// s.mutateBranch: the same role check, then the HA leader gate (503 "not
	// leader" on non-leaders), then the handler on a context detached from the
	// client connection — so only the leader writes, and a dropped connection
	// never aborts a half-done saga.
	v1.HandleFunc("POST /v1/sources", s.mutate(admin, s.createSource))
	v1.HandleFunc("GET /v1/sources", s.requireRole(viewer, s.listSources))
	v1.HandleFunc("DELETE /v1/sources/{name}", s.mutate(admin, s.removeSource))
	v1.HandleFunc("POST /v1/sources/{name}/refresh", s.mutate(admin, s.refreshSource))
	v1.HandleFunc("PUT /v1/sources/{name}/mask", s.mutate(admin, s.setMaskScripts))
	v1.HandleFunc("GET /v1/sources/{name}/mask", s.requireRole(viewer, s.getMaskScripts))
	v1.HandleFunc("POST /v1/branches", s.mutateBranch(operator, s.createBranch))
	v1.HandleFunc("GET /v1/branches", s.requireRole(viewer, s.listBranches))
	v1.HandleFunc("GET /v1/branches/{name}", s.requireRole(viewer, s.getBranch))
	v1.HandleFunc("GET /v1/branches/{name}/usage", s.requireRole(viewer, s.branchUsage))
	// diff is a GET but not a read: it writes a throwaway registry row and
	// provisions (then destroys) a full Postgres instance, so it is
	// operator-level and leader-only like any other branch saga.
	v1.HandleFunc("GET /v1/branches/{name}/diff", s.mutateBranch(operator, s.branchDiff))
	v1.HandleFunc("GET /v1/branches/{name}/history", s.requireRole(viewer, s.branchHistory))
	v1.HandleFunc("DELETE /v1/branches/{name}", s.mutateBranch(operator, s.destroyBranch))
	v1.HandleFunc("POST /v1/branches/{name}/reset", s.mutateBranch(operator, s.resetBranch))
	v1.HandleFunc("POST /v1/branches/{name}/recover", s.mutateBranch(operator, s.recoverBranch))
	v1.HandleFunc("GET /v1/reconcile/plan", s.requireRole(viewer, s.reconcilePlan))
	v1.HandleFunc("POST /v1/reconcile", s.mutateBranch(operator, s.reconcileApply))
	v1.HandleFunc("POST /v1/tokens", s.mutate(admin, s.createToken))
	v1.HandleFunc("GET /v1/tokens", s.requireRole(admin, s.listTokens))
	v1.HandleFunc("DELETE /v1/tokens/{name}", s.mutate(admin, s.revokeToken))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	// /readyz and /metrics sit outside the bearer auth: Prometheus scrapers
	// and kubelet readiness probes do not present a token, and neither leaks
	// secrets (metrics are aggregate; readiness is a boolean).
	mux.HandleFunc("GET /readyz", s.readyz)
	if s.metrics != nil {
		mux.Handle("GET /metrics", s.metrics)
	}
	// static UI assets carry no secrets and are served without auth; every
	// API call the page makes goes through /v1 and needs the bearer token.
	mux.Handle("GET /ui/", uiHandler())
	// Each /v1 handler is individually wrapped with requireRole (bearer auth +
	// minimum-role check), so the mux is mounted directly.
	mux.Handle("/v1/", v1)
	return mux
}

// readyz reports readiness via the injected checker: 200 when the registry is
// reachable and the driver responds, 503 otherwise. With no checker wired it
// reports ready (process is up).
func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	if s.ready != nil {
		if err := s.ready(r.Context()); err != nil {
			writeError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}
