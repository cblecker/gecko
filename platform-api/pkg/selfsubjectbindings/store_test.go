package selfsubjectbindings

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-logr/logr"

	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage"
	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage/memory"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"
	"github.com/openshift-online/gecko/platform-api/pkg/authn"
	"github.com/openshift-online/gecko/platform-api/pkg/authz"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	runtimeschema "k8s.io/apimachinery/pkg/runtime/schema"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

func newTestStores(t *testing.T) authz.Stores {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := privatev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	stores, err := authz.NewStores(func(resourceType string, scheme *runtime.Scheme, gvk runtimeschema.GroupVersionKind) (storage.ResourceStore, error) {
		return memory.NewMemoryStore(resourceType, scheme, gvk), nil
	}, scheme)
	if err != nil {
		t.Fatal(err)
	}
	return stores
}

func seedViewerBinding(t *testing.T, stores authz.Stores, namespace, name string, conditions []privatev1.RoleBindingRequirement) {
	t.Helper()
	role := &privatev1.PlatformRole{Spec: privatev1.PlatformRoleSpec{Permissions: []string{"cluster.get"}}}
	role.Name = "cluster-viewer"
	role.SetGroupVersionKind(privatev1.GroupVersion.WithKind("PlatformRole"))
	if err := stores.PlatformRoles.Create(context.Background(), role); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	binding := &privatev1.RoleBinding{
		Spec: privatev1.RoleBindingSpec{
			Subject:    bobSubject,
			RoleRef:    privatev1.RoleRef{Kind: "PlatformRole", Name: "cluster-viewer", APIGroup: privatev1.GroupVersion.Group},
			Conditions: conditions,
		},
	}
	binding.Name = name
	binding.Namespace = namespace
	binding.SetGroupVersionKind(privatev1.GroupVersion.WithKind("RoleBinding"))
	if err := stores.RoleBindings.Create(context.Background(), binding); err != nil {
		t.Fatal(err)
	}
}

// bobSubject is the principal used by store-level tests.
const bobSubject = "bob@example.com"

func newTestStore(t *testing.T) (*Store, authz.Stores) {
	t.Helper()
	stores := newTestStores(t)
	authorizer, err := authz.NewAuthorizer(context.Background(), stores, logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	return NewStore(authorizer, logr.Discard()), stores
}

func TestStoreListServesSnapshotEntries(t *testing.T) {
	store, stores := newTestStore(t)
	seedViewerBinding(t, stores, "customer-project", "bob-viewer", nil)
	if err := store.authorizer.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}

	ctx := authn.WithUser(context.Background(), "bob@example.com")
	list, err := store.List(ctx, storage.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	typed, ok := list.(*privatev1.SelfSubjectBindingList)
	if !ok {
		t.Fatalf("unexpected list type %T", list)
	}
	if len(typed.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(typed.Items))
	}

	item := typed.Items[0]
	if item.Name != "bob-viewer" || item.Namespace != "customer-project" {
		t.Fatalf("entry = %s/%s, want bob-viewer/customer-project", item.Namespace, item.Name)
	}
	if len(item.Status.Permissions) != 1 || item.Status.Permissions[0] != "cluster.get" {
		t.Errorf("permissions = %v, want [cluster.get]", item.Status.Permissions)
	}
	if item.Spec.RoleRef.Name != "cluster-viewer" {
		t.Errorf("roleRef.name = %q, want cluster-viewer", item.Spec.RoleRef.Name)
	}
	if item.ResourceVersion == "" || item.ResourceVersion == "0" {
		t.Errorf("resourceVersion = %q, want the snapshot generation", item.ResourceVersion)
	}
}

func TestStoreListRecordsOnlyEffectiveBindings(t *testing.T) {
	store, stores := newTestStore(t)
	seedViewerBinding(t, stores, "customer-project", "bob-viewer", nil)
	dangling := &privatev1.RoleBinding{
		Spec: privatev1.RoleBindingSpec{
			Subject: "bob@example.com",
			RoleRef: privatev1.RoleRef{Kind: "PlatformRole", Name: "deleted-role", APIGroup: privatev1.GroupVersion.Group},
		},
	}
	dangling.Name = "bob-dangling"
	dangling.Namespace = "dangling-project"
	dangling.SetGroupVersionKind(privatev1.GroupVersion.WithKind("RoleBinding"))
	if err := stores.RoleBindings.Create(context.Background(), dangling); err != nil {
		t.Fatal(err)
	}
	if err := store.authorizer.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}

	list, err := store.List(authn.WithUser(context.Background(), bobSubject), storage.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	typed := list.(*privatev1.SelfSubjectBindingList)
	if len(typed.Items) != 1 {
		t.Fatalf("items = %d, want 1: a binding that grants nothing must not be served", len(typed.Items))
	}
	if typed.Items[0].Name != "bob-viewer" {
		t.Fatalf("entry = %s, want bob-viewer", typed.Items[0].Name)
	}
}

func TestStoreListRejectsSelectorsAndFilters(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := authn.WithUser(context.Background(), "bob@example.com")

	if _, err := store.List(ctx, storage.ListOptions{FieldFilters: map[string]string{"metadata.name": "bob-viewer"}}); err == nil {
		t.Error("List with FieldFilters = nil error, want rejection")
	}
	if _, err := store.List(ctx, storage.ListOptions{ListOptions: metav1.ListOptions{LabelSelector: "app=x"}}); err == nil {
		t.Error("List with LabelSelector = nil error, want rejection")
	}
	if _, err := store.List(ctx, storage.ListOptions{ShardSelector: &storage.ShardSelector{Index: 0, Count: 2}}); err == nil {
		t.Error("List with ShardSelector = nil error, want rejection")
	}
	if _, err := store.List(ctx, storage.ListOptions{Namespace: "customer-project"}); err == nil {
		t.Error("List with Namespace = nil error, want rejection")
	}
}

func seedPaginationFleet(t *testing.T) (*Store, authz.Stores) {
	t.Helper()
	store, stores := newTestStore(t)
	nameCondition := []privatev1.RoleBindingRequirement{{Key: "name", Operator: "In", Values: []string{"*"}}}
	seedViewerBinding(t, stores, "project-b", "b", nameCondition)
	seedViewerBinding(t, stores, "project-c", "c", nameCondition)
	seedViewerBinding(t, stores, "project-d", "d", nameCondition)
	if err := store.authorizer.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	return store, stores
}

func TestStoreListPagination(t *testing.T) {
	store, _ := seedPaginationFleet(t)
	ctx := authn.WithUser(context.Background(), "bob@example.com")

	// Page size below the total: continue token and remaining count.
	page, err := store.List(ctx, storage.ListOptions{ListOptions: metav1.ListOptions{Limit: 2}})
	if err != nil {
		t.Fatal(err)
	}
	typed := page.(*privatev1.SelfSubjectBindingList)
	if len(typed.Items) != 2 || typed.Continue == "" || typed.RemainingItemCount == nil || *typed.RemainingItemCount != 1 {
		t.Fatalf("first page = %d items, continue %q, remaining %v; want 2, non-empty, 1",
			len(typed.Items), typed.Continue, typed.RemainingItemCount)
	}
	second, err := store.List(ctx, storage.ListOptions{ListOptions: metav1.ListOptions{Limit: 2, Continue: typed.Continue}})
	if err != nil {
		t.Fatal(err)
	}
	typedSecond := second.(*privatev1.SelfSubjectBindingList)
	if len(typedSecond.Items) != 1 || typedSecond.Continue != "" || typedSecond.RemainingItemCount != nil {
		t.Fatalf("second page = %d items, continue %q, remaining %v; want 1, empty, nil",
			len(typedSecond.Items), typedSecond.Continue, typedSecond.RemainingItemCount)
	}
	if typedSecond.Items[0].Name != "d" {
		t.Errorf("second page first item = %s, want d", typedSecond.Items[0].Name)
	}

	// Exact page size: no continue token, no remaining count.
	exact, err := store.List(ctx, storage.ListOptions{ListOptions: metav1.ListOptions{Limit: 3}})
	if err != nil {
		t.Fatal(err)
	}
	typedExact := exact.(*privatev1.SelfSubjectBindingList)
	if len(typedExact.Items) != 3 || typedExact.Continue != "" || typedExact.RemainingItemCount != nil {
		t.Fatalf("exact page = %d items, continue %q, remaining %v; want 3, empty, nil",
			len(typedExact.Items), typedExact.Continue, typedExact.RemainingItemCount)
	}

	// An invalid continue token is a client error, not 500-worthy silence.
	if _, err := store.List(ctx, storage.ListOptions{ListOptions: metav1.ListOptions{Continue: "not-a-token"}}); err == nil {
		t.Error("List with invalid continue token = nil error, want rejection")
	}
}

func TestStoreListContinueAcrossReload(t *testing.T) {
	store, stores := seedPaginationFleet(t)
	ctx := authn.WithUser(context.Background(), "bob@example.com")

	first, err := store.List(ctx, storage.ListOptions{ListOptions: metav1.ListOptions{Limit: 1}})
	if err != nil {
		t.Fatal(err)
	}
	token := first.(*privatev1.SelfSubjectBindingList).Continue
	if token == "" {
		t.Fatal("first page has no continue token")
	}

	// New binding and a reload: position-based tokens must keep working.
	seedViewerBinding(t, stores, "project-a", "a", nil)
	if err := store.authorizer.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}

	second, err := store.List(ctx, storage.ListOptions{ListOptions: metav1.ListOptions{Limit: 10, Continue: token}})
	if err != nil {
		t.Fatalf("continue across reload: %v", err)
	}
	typed := second.(*privatev1.SelfSubjectBindingList)
	names := make([]string, 0, len(typed.Items))
	for _, item := range typed.Items {
		names = append(names, item.Name)
	}
	// The token skips through project-b; project-a sorts before it, so
	// the new binding appears only on a fresh first page.
	for _, name := range names {
		if name == "b" {
			t.Errorf("continue page re-served skipped item %q: %v", name, names)
		}
	}
	if len(names) == 0 {
		t.Error("continue page after reload is empty")
	}
}

func TestStoreListMutationIsolation(t *testing.T) {
	store, _ := seedPaginationFleet(t)
	ctx := authn.WithUser(context.Background(), "bob@example.com")

	list, err := store.List(ctx, storage.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	items := list.(*privatev1.SelfSubjectBindingList).Items
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3", len(items))
	}
	items[0].Status.Permissions[0] = "mutated"
	items[0].Status.Permissions = append(items[0].Status.Permissions, "mutated-extra")
	items[0].Spec.Conditions[0].Values[0] = "mutated"

	again, err := store.List(ctx, storage.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fresh := again.(*privatev1.SelfSubjectBindingList).Items
	if len(fresh) != 3 {
		t.Fatalf("fresh items = %d, want 3", len(fresh))
	}
	for _, item := range fresh {
		for _, permission := range item.Status.Permissions {
			if strings.Contains(permission, "mutated") {
				t.Errorf("permission %q leaked from a mutated returned entry", permission)
			}
		}
		for _, condition := range item.Spec.Conditions {
			for _, value := range condition.Values {
				if value == "mutated" {
					t.Errorf("condition value %q leaked from a mutated returned entry", value)
				}
			}
		}
	}
}

func TestStoreWriteVerbsRejected(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Get(ctx, "", "anything"); !apierrors.IsNotFound(err) {
		t.Errorf("Get = %v, want NotFound", err)
	}
	if err := store.Create(ctx, &privatev1.SelfSubjectBinding{}); !apierrors.IsForbidden(err) {
		t.Errorf("Create = %v, want Forbidden", err)
	}
	if err := store.Update(ctx, &privatev1.SelfSubjectBinding{}); !apierrors.IsForbidden(err) {
		t.Errorf("Update = %v, want Forbidden", err)
	}
	if err := store.Delete(ctx, "", "anything"); !apierrors.IsForbidden(err) {
		t.Errorf("Delete = %v, want Forbidden", err)
	}
	if _, _, err := store.Watch(ctx, storage.ListOptions{}, "0"); err == nil {
		t.Error("Watch = nil error, want rejection")
	}
}

func TestStoreListFailsClosed(t *testing.T) {
	store, _ := newTestStore(t)

	// No authenticated principal: empty list, not an error.
	list, err := store.List(context.Background(), storage.ListOptions{})
	if err != nil {
		t.Fatalf("List without principal: %v", err)
	}
	if typed := list.(*privatev1.SelfSubjectBindingList); len(typed.Items) != 0 {
		t.Errorf("items = %d, want 0 without a principal", len(typed.Items))
	}

	// Nil authorizer (auth disabled): empty list, not an error.
	nilStore := NewStore(nil, logr.Discard())
	list, err = nilStore.List(authn.WithUser(context.Background(), "bob@example.com"), storage.ListOptions{})
	if err != nil {
		t.Fatalf("List with nil authorizer: %v", err)
	}
	if typed := list.(*privatev1.SelfSubjectBindingList); len(typed.Items) != 0 {
		t.Errorf("items = %d, want 0 with a nil authorizer", len(typed.Items))
	}
}

func TestStoreListRequiresNoStoreAccess(t *testing.T) {
	// Arm the guard after the initial reload: any store access during
	// List must panic the test, proving the list is snapshot-backed.
	armed := &atomic.Bool{}
	scheme := runtime.NewScheme()
	if err := privatev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	stores, err := authz.NewStores(func(resourceType string, scheme *runtime.Scheme, gvk runtimeschema.GroupVersionKind) (storage.ResourceStore, error) {
		return armedStore{inner: memory.NewMemoryStore(resourceType, scheme, gvk), armed: armed}, nil
	}, scheme)
	if err != nil {
		t.Fatal(err)
	}
	seedViewerBinding(t, stores, "customer-project", "bob-viewer", nil)

	authorizer, err := authz.NewAuthorizer(context.Background(), stores, logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(authorizer, logr.Discard())

	armed.Store(true)
	list, err := store.List(authn.WithUser(context.Background(), "bob@example.com"), storage.ListOptions{})
	if err != nil {
		t.Fatalf("List with armed stores: %v", err)
	}
	if typed := list.(*privatev1.SelfSubjectBindingList); len(typed.Items) != 1 {
		t.Errorf("items = %d, want 1 from the snapshot", len(typed.Items))
	}
}

// armedStore forwards to the inner store until armed; afterwards every
// operation panics, proving a code path touches no stores.
//
//nolint:kubeapilinter // Test-only failing-store guard, not a serialized API type.
type armedStore struct {
	inner storage.ResourceStore
	armed *atomic.Bool
}

func (s armedStore) guard() {
	if s.armed.Load() {
		panic("store accessed after arming")
	}
}

func (s armedStore) Create(ctx context.Context, obj client.Object) error {
	s.guard()
	return s.inner.Create(ctx, obj)
}

func (s armedStore) Get(ctx context.Context, namespace, name string) (client.Object, error) {
	s.guard()
	return s.inner.Get(ctx, namespace, name)
}

func (s armedStore) List(ctx context.Context, opts storage.ListOptions) (client.ObjectList, error) {
	s.guard()
	return s.inner.List(ctx, opts)
}

func (s armedStore) Update(ctx context.Context, obj client.Object) error {
	s.guard()
	return s.inner.Update(ctx, obj)
}

func (s armedStore) Delete(ctx context.Context, namespace, name string) error {
	s.guard()
	return s.inner.Delete(ctx, namespace, name)
}

func (s armedStore) Watch(ctx context.Context, opts storage.ListOptions, resourceVersion string) (<-chan storage.ResourceEvent, func(), error) {
	s.guard()
	return s.inner.Watch(ctx, opts, resourceVersion)
}
