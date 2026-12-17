// Package selfsubjectbindings provides the derived, read-only store
// backing the selfsubjectbindings.gcp.managed.openshift.io/v1 resource.
// Entries are synthesized on read from the authorization snapshot the
// server also enforces; nothing is persisted and the caller cannot reach
// another principal's grants. See docs/selfsubjectbindings.md for the
// semantics.
package selfsubjectbindings

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/go-logr/logr"

	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"
	"github.com/openshift-online/gecko/platform-api/pkg/authn"
	"github.com/openshift-online/gecko/platform-api/pkg/authz"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

var groupResource = schema.GroupResource{Group: privatev1.GroupVersion.Group, Resource: "selfsubjectbindings"}

// errNoPrincipal marks requests without a caller identity. The public API
// always carries one (authn middleware); the private serving path does
// not, and the store fails closed: empty list.
var errNoPrincipal = errors.New("no authenticated principal in request context")

// Store is a derived storage.ResourceStore for SelfSubjectBinding. It
// persists nothing: Create, Update, and Delete are rejected, and List
// synthesizes the caller's own bindings from the authorization snapshot.
// List reads no stores; a snapshot reload is the only data path.
//
//nolint:kubeapilinter // Derived storage backend, not a serialized API type.
type Store struct {
	authorizer *authz.Authorizer
	logger     logr.Logger
}

// NewStore returns a derived store for SelfSubjectBinding. A nil
// authorizer (auth disabled) fails closed: every list is empty.
func NewStore(authorizer *authz.Authorizer, logger logr.Logger) *Store {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	return &Store{authorizer: authorizer, logger: logger}
}

// Get is not supported: the resource is a single collection view.
func (s *Store) Get(_ context.Context, _, name string) (client.Object, error) {
	return nil, apierrors.NewNotFound(groupResource, name)
}

// List returns one entry per binding of the caller, with the referenced
// role's permissions inlined and the server's own effectiveness verdict.
// Entries come from the authorization snapshot, ordered by
// (namespace, name); metadata.resourceVersion is the snapshot generation.
func (s *Store) List(ctx context.Context, opts storage.ListOptions) (client.ObjectList, error) {
	if opts.Namespace != "" {
		return nil, apierrors.NewBadRequest("selfsubjectbindings are cluster-scoped")
	}
	if len(opts.FieldFilters) > 0 {
		// Fail closed rather than return an unfiltered list for a caller
		// that asked for a filtered one.
		return nil, apierrors.NewBadRequest("field filters are not supported for derived selfsubjectbindings")
	}
	if opts.LabelSelector != "" {
		// Derived entries carry no labels; fail closed rather than
		// silently return an empty or unfiltered list.
		return nil, apierrors.NewBadRequest("label selectors are not supported for derived selfsubjectbindings")
	}
	if opts.ShardSelector != nil {
		// Derived entries are not shardable; fail closed rather than
		// silently return the full unsharded list.
		return nil, apierrors.NewBadRequest("shard selectors are not supported for derived selfsubjectbindings")
	}
	email, err := principal(ctx)
	if errors.Is(err, errNoPrincipal) {
		return emptyList("0"), nil
	}
	if err != nil {
		return nil, err
	}

	bindings, generation := s.authorizer.BindingsForSubject(email)
	rv := strconv.FormatUint(generation, 10)

	continueToken, err := storage.DecodeContinueToken(opts.Continue)
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}

	capacity := len(bindings)
	if opts.Limit > 0 && int64(capacity) > opts.Limit {
		capacity = int(opts.Limit)
	}
	items := make([]privatev1.SelfSubjectBinding, 0, capacity)
	var remaining int64
	for _, binding := range bindings {
		// Entries are ordered by (namespace, name); skip through the
		// last returned position. The token stays position-based so it
		// keeps working across snapshot generations and replicas.
		if continueToken != nil {
			before := binding.Namespace < continueToken.Namespace ||
				(binding.Namespace == continueToken.Namespace && binding.Name <= continueToken.Name)
			if before {
				continue
			}
		}
		// Past the requested page with no per-item filter: counting the
		// rest for remainingItemCount needs no conversion. The public
		// route installs no item filter, so small pages stop paying for
		// the caller's whole tail.
		if opts.Limit > 0 && opts.ItemFilter == nil && int64(len(items)) >= opts.Limit {
			remaining++
			continue
		}
		item := entry(binding, rv)
		allowed, err := storage.FilterItem(ctx, opts.ItemFilter, &item)
		if err != nil {
			return nil, fmt.Errorf("filter list item: %w", err)
		}
		if !allowed {
			continue
		}
		items = append(items, item)
	}

	list := &privatev1.SelfSubjectBindingList{}
	setContinue := ""
	if opts.Limit > 0 && (remaining > 0 || int64(len(items)) > opts.Limit) {
		last := items[opts.Limit-1]
		token, err := storage.EncodeContinueToken(&storage.ContinueToken{
			Namespace:       last.Namespace,
			Name:            last.Name,
			ResourceVersion: rv,
		})
		if err != nil {
			return nil, err
		}
		setContinue = token
		if int64(len(items)) > opts.Limit {
			// Filtered path converted past the limit; count the overshoot.
			remaining = int64(len(items)) - opts.Limit
			items = items[:opts.Limit]
		}
		list.RemainingItemCount = &remaining
	}
	list.Items = items
	list.SetResourceVersion(rv)
	if setContinue != "" {
		list.SetContinue(setContinue)
	}
	list.SetGroupVersionKind(privatev1.GroupVersion.WithKind("SelfSubjectBindingList"))
	return list, nil
}

// Create is rejected: entries are derived, not stored.
func (s *Store) Create(_ context.Context, _ client.Object) error {
	return apierrors.NewForbidden(groupResource, "", fmt.Errorf("selfsubjectbindings are derived and read-only"))
}

// Update is rejected: entries are derived, not stored.
func (s *Store) Update(_ context.Context, _ client.Object) error {
	return apierrors.NewForbidden(groupResource, "", fmt.Errorf("selfsubjectbindings are derived and read-only"))
}

// Delete is rejected: entries are derived, not stored.
func (s *Store) Delete(_ context.Context, _, _ string) error {
	return apierrors.NewForbidden(groupResource, "", fmt.Errorf("selfsubjectbindings are derived and read-only"))
}

// Watch is not supported for derived entries.
func (s *Store) Watch(_ context.Context, _ storage.ListOptions, _ string) (<-chan storage.ResourceEvent, func(), error) {
	return nil, nil, fmt.Errorf("watch is not supported for derived selfsubjectbindings")
}

// entry converts one resolved binding to its API form, deep-copying the
// shared snapshot state. resourceVersion is the snapshot generation.
func entry(binding authz.ResolvedBinding, rv string) privatev1.SelfSubjectBinding {
	var conditions []privatev1.RoleBindingRequirement
	for i := range binding.Conditions {
		conditions = append(conditions, *binding.Conditions[i].DeepCopy())
	}

	// append to a fresh non-nil slice keeps the field non-nil even for an
	// empty permission list, and never aliases snapshot state.
	permissions := append([]string{}, binding.Permissions...)

	return privatev1.SelfSubjectBinding{
		TypeMeta: metav1.TypeMeta{
			APIVersion: privatev1.GroupVersion.String(),
			Kind:       "SelfSubjectBinding",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            binding.Name,
			Namespace:       binding.Namespace,
			ResourceVersion: rv,
		},
		Spec: privatev1.SelfSubjectBindingSpec{
			RoleRef:    binding.RoleRef,
			Conditions: conditions,
		},
		Status: privatev1.SelfSubjectBindingStatus{
			Permissions: permissions,
		},
	}
}

func emptyList(rv string) *privatev1.SelfSubjectBindingList {
	list := &privatev1.SelfSubjectBindingList{}
	list.SetResourceVersion(rv)
	list.SetGroupVersionKind(privatev1.GroupVersion.WithKind("SelfSubjectBindingList"))
	return list
}

func principal(ctx context.Context) (string, error) {
	email, ok := authn.UserFromContext(ctx)
	if !ok || email == "" {
		return "", errNoPrincipal
	}
	return email, nil
}

var _ storage.ResourceStore = (*Store)(nil)
