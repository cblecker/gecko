package authz

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/cedar-policy/cedar-go"
	"github.com/go-logr/logr"
)

// Authorizer evaluates public API requests against an atomically replaced
// authorization snapshot: the Cedar policy set, the per-subject binding
// index, and the entity parents for each principal all come from one
// build, so the served binding list and every enforcement decision can
// never disagree.
type Authorizer struct {
	stores   Stores
	reloadMu sync.Mutex
	// generation counts successful reloads; guarded by reloadMu.
	generation uint64
	snapshot   atomic.Pointer[authzSnapshot]
	logger     logr.Logger
}

// NewAuthorizer performs the initial policy build synchronously. An empty
// policy set is valid and provides the required default-deny behavior.
func NewAuthorizer(ctx context.Context, stores Stores, logger logr.Logger) (*Authorizer, error) {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	a := &Authorizer{
		stores: stores,
		logger: logger,
	}
	if err := a.Reload(ctx); err != nil {
		return nil, err
	}
	return a, nil
}

// Reload rebuilds and atomically installs the authorization snapshot. On
// failure, the previous snapshot remains active.
func (a *Authorizer) Reload(ctx context.Context) error {
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()

	snapshot, err := generateSnapshot(ctx, a.stores, a.logger)
	if err != nil {
		return err
	}
	a.generation++
	snapshot.generation = a.generation
	a.snapshot.Store(snapshot)
	return nil
}

// BindingsForSubject returns the effective bindings whose subject is
// email, ordered by (namespace, name), together with the snapshot
// generation they come from. The result is shared read-only state and
// must not be mutated. A nil authorizer, an unreloaded authorizer, or an
// empty email yields no bindings; callers fail closed.
func (a *Authorizer) BindingsForSubject(email string) ([]ResolvedBinding, uint64) {
	if a == nil || email == "" {
		return nil, 0
	}
	snapshot := a.snapshot.Load()
	if snapshot == nil {
		return nil, 0
	}
	return snapshot.bySubject[email], snapshot.generation
}

// Authorize evaluates one namespace-scoped public API request without
// object-specific Cedar context.
func (a *Authorizer) Authorize(ctx context.Context, email string, action Action, namespace string) (bool, error) {
	return a.AuthorizeWithContext(ctx, email, action, namespace, cedar.NewRecord(nil))
}

// authorizationView pins one snapshot generation for a requester: the
// policy set and the caller's entity set from the same build. Reusing it
// across the authorization checks of one request keeps the whole request
// on one generation and avoids rebuilding the entity graph per object.
type authorizationView struct {
	policies *cedar.PolicySet
	entities cedar.EntityMap
}

// ViewFor returns the caller's authorization view from the current
// snapshot (false when none is loaded or the authorizer is nil). The
// view is read-only and safe for concurrent use.
func (a *Authorizer) ViewFor(email string) (*authorizationView, bool) {
	if a == nil || email == "" {
		return nil, false
	}
	snapshot := a.snapshot.Load()
	if snapshot == nil {
		return nil, false
	}
	return &authorizationView{
		policies: snapshot.policies,
		entities: entitiesForSubject(email, snapshot.bySubject[email]),
	}, true
}

// AuthorizeWithContext evaluates one namespace-scoped public API request with
// the supplied effective object state. The entity set and the policy set
// are both taken from the same snapshot; no store is read.
func (a *Authorizer) AuthorizeWithContext(_ context.Context, email string, action Action, namespace string, requestContext cedar.Record) (bool, error) {
	view, ok := a.ViewFor(email)
	if !ok {
		if email == "" {
			return false, fmt.Errorf("principal is empty")
		}
		return false, nil
	}
	return a.authorizeWith(email, view, action, namespace, requestContext)
}

// authorizeWith evaluates one request against a pinned view: the policy
// set and the entity set always come from the same snapshot generation.
func (a *Authorizer) authorizeWith(email string, view *authorizationView, action Action, namespace string, requestContext cedar.Record) (bool, error) {
	if email == "" {
		return false, fmt.Errorf("principal is empty")
	}
	if namespace == "" {
		return false, nil
	}
	decision, diagnostic := cedar.Authorize(view.policies, view.entities, cedar.Request{
		Principal: cedar.NewEntityUID("User", cedar.String(email)),
		Action:    cedar.NewEntityUID("Action", cedar.String(action)),
		Resource:  cedar.NewEntityUID("Namespace", cedar.String(namespace)),
		Context:   requestContext,
	})
	if decision == cedar.Allow {
		if len(diagnostic.Errors) > 0 {
			a.logger.Info("cedar policy evaluation reported diagnostics for non-authorizing bindings", "diagnosticCount", len(diagnostic.Errors))
		}
		return true, nil
	}
	if len(diagnostic.Errors) > 0 {
		a.logger.Error(fmt.Errorf("cedar policy evaluation failed"), "authorization denied after cedar policy evaluation errors", "diagnosticCount", len(diagnostic.Errors))
		return false, fmt.Errorf("cedar evaluation failed")
	}
	return false, nil
}

// Stores returns the stores used by the authorizer. It is primarily useful
// for wiring validator dependencies and focused tests.
func (a *Authorizer) Stores() Stores { return a.stores }
