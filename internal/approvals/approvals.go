// SPDX-License-Identifier: AGPL-3.0-only

// Package approvals is the owner's single place to approve or deny what
// others asked to do: an agent's admin request over MCP, or a fix Warden
// wants to make that needs admin rights. Each source keeps its own
// requests (Provider); the registry serves them on one API, so the
// approval page and its notification links work the same for all.
package approvals

import (
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/kushalpandya/wargo/internal/audit"
	"github.com/kushalpandya/wargo/internal/auth"
	"github.com/kushalpandya/wargo/internal/httpx"
)

// The states of a request.
const (
	StatePending  = "pending"
	StateApproved = "approved"
	StateDenied   = "denied"
	StateExpired  = "expired"
)

// Sources of a request (Item.Source).
const (
	SourceAgent  = "agent"
	SourceWarden = "warden"
)

// MaxPending bounds the requests waiting at once across every source, and
// MaxSourcePending those of one agent or of Warden.
const (
	MaxPending       = 50
	MaxSourcePending = 10
)

// ErrNotFound answers for a request that is not (or no longer) known.
var ErrNotFound = httpx.Errorf(http.StatusNotFound, "not_found", "No such request; it may have expired.")

// Item is the part of a request every source shares, enough to list it.
// A provider's full view (Get, Approve, Deny) embeds these fields.
type Item struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	// Who asks: the agent's name, or "Warden".
	Who     string    `json:"who"`
	Summary string    `json:"summary"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires"`
	State   string    `json:"state"`
}

// Provider is one source of requests. IDs are random, so at most one
// provider knows a given id. A view is what the approval page shows: any
// JSON object with Item's fields.
type Provider interface {
	// Items lists the requests still remembered.
	Items() []Item
	// View is request id, or false if this provider does not know it.
	View(id string) (any, bool)
	// Approve runs request id for the owner's request r and returns its
	// view after. An error whose code asks for a credential
	// (CredentialAnswer) leaves it pending, so the browser can prompt and
	// approve again.
	Approve(r *http.Request, id string) (any, error)
	// Deny refuses request id for the owner's request r.
	Deny(r *http.Request, id string) (any, error)
}

// CredentialAnswer says whether an error code means the action wants a
// (different) credential and did nothing.
func CredentialAnswer(code string) bool {
	return code == "elevation_required" || code == "elevation_failed" || code == "throttled"
}

// Registry holds the providers. A nil *Registry has none.
type Registry struct {
	mu        sync.Mutex
	providers []Provider
}

func New() *Registry { return &Registry{} }

// Add registers p. Call it before serving starts.
func (g *Registry) Add(p Provider) {
	if g == nil || p == nil {
		return
	}
	g.mu.Lock()
	g.providers = append(g.providers, p)
	g.mu.Unlock()
}

func (g *Registry) list() []Provider {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.providers)
}

// Waiting counts the pending requests of every provider but except, so a
// source can keep all of them together under MaxPending.
func (g *Registry) Waiting(except Provider) int {
	n := 0
	for _, p := range g.list() {
		if p == except {
			continue
		}
		for _, it := range p.Items() {
			if it.State == StatePending {
				n++
			}
		}
	}
	return n
}

// find is the provider that knows id.
func (g *Registry) find(id string) (Provider, any, bool) {
	for _, p := range g.list() {
		if v, ok := p.View(id); ok {
			return p, v, true
		}
	}
	return nil, nil, false
}

// OwnerOnly wraps fn for routes only the owner may use: agent tokens are
// refused, and a browser session is required (the private API is already
// behind one; this keeps it so if that ever changes).
func OwnerOnly(fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return httpx.Handler(func(w http.ResponseWriter, r *http.Request) error {
		if _, ok := audit.AgentFrom(r.Context()); ok {
			return httpx.ErrForbidden
		}
		if auth.FromContext(r.Context()) == nil {
			return httpx.ErrUnauthorized
		}
		return fn(w, r)
	})
}

// Register adds the approval API, for the owner only.
func (g *Registry) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/approvals", OwnerOnly(g.handleList))
	mux.HandleFunc("GET /api/approvals/{id}", OwnerOnly(g.handleGet))
	mux.HandleFunc("POST /api/approvals/{id}/approve", OwnerOnly(g.handleApprove))
	mux.HandleFunc("POST /api/approvals/{id}/deny", OwnerOnly(g.handleDeny))
}

func (g *Registry) handleList(w http.ResponseWriter, r *http.Request) error {
	out := []Item{}
	for _, p := range g.list() {
		out = append(out, p.Items()...)
	}
	slices.SortFunc(out, func(x, y Item) int { return y.Created.Compare(x.Created) })
	httpx.OK(w, out)
	return nil
}

func (g *Registry) handleGet(w http.ResponseWriter, r *http.Request) error {
	_, v, ok := g.find(r.PathValue("id"))
	if !ok {
		return ErrNotFound
	}
	httpx.OK(w, v)
	return nil
}

func (g *Registry) handleApprove(w http.ResponseWriter, r *http.Request) error {
	return g.decide(w, r, Provider.Approve)
}

func (g *Registry) handleDeny(w http.ResponseWriter, r *http.Request) error {
	return g.decide(w, r, Provider.Deny)
}

func (g *Registry) decide(w http.ResponseWriter, r *http.Request, act func(Provider, *http.Request, string) (any, error)) error {
	id := r.PathValue("id")
	p, _, ok := g.find(id)
	if !ok {
		return ErrNotFound
	}
	v, err := act(p, r, id)
	if err != nil {
		return err
	}
	httpx.OK(w, v)
	return nil
}
