package authz

import (
	"context"
	"errors"
	"testing"

	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	"k8s.io/apimachinery/pkg/runtime"
	runtimeschema "k8s.io/apimachinery/pkg/runtime/schema"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestSnapshotRecordsOnlyEffectiveBindings seeds one binding per failure
// mode plus valid ones; only the valid ones may appear in the index.
func TestSnapshotRecordsOnlyEffectiveBindings(t *testing.T) {
	stores, authorizer := newTestAuthorizer(t)

	createRole := func(name string, permissions []string) {
		role := &privatev1.PlatformRole{Spec: privatev1.PlatformRoleSpec{Permissions: permissions}}
		role.Name = name
		role.SetGroupVersionKind(privatev1.GroupVersion.WithKind("PlatformRole"))
		if err := stores.PlatformRoles.Create(context.Background(), role); err != nil {
			t.Fatal(err)
		}
	}
	createBinding := func(namespace, name string, roleRef privatev1.RoleRef, conditions []privatev1.RoleBindingRequirement) {
		binding := &privatev1.RoleBinding{
			Spec: privatev1.RoleBindingSpec{
				Subject:    "alice@example.com",
				RoleRef:    roleRef,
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
	platformRoleRef := func(name string) privatev1.RoleRef {
		return privatev1.RoleRef{Kind: "PlatformRole", Name: name, APIGroup: privatev1.GroupVersion.Group}
	}

	createRole("viewer", []string{"cluster.get"})
	createRole("empty", nil)
	createRole("weird", []string{"not.a.permission"})

	// Effective, unconditional.
	createBinding("ns-active", "active", platformRoleRef("viewer"), nil)
	// Effective, valid conditions.
	createBinding("ns-conditioned", "conditioned", platformRoleRef("viewer"),
		[]privatev1.RoleBindingRequirement{{Key: "name", Operator: "In", Values: []string{"*"}}})
	// Referenced role is missing.
	createBinding("ns-dangling", "dangling", platformRoleRef("missing-role"), nil)
	// Unsupported API group.
	createBinding("ns-group", "wrong-group", privatev1.RoleRef{Kind: "PlatformRole", Name: "viewer", APIGroup: "wrong.group"}, nil)
	// Unsupported kind.
	createBinding("ns-kind", "wrong-kind", privatev1.RoleRef{Kind: "Widget", Name: "viewer", APIGroup: privatev1.GroupVersion.Group}, nil)
	// Role exists but grants nothing.
	createBinding("ns-empty", "empty-role", platformRoleRef("empty"), nil)
	// Role references a permission the server does not map.
	createBinding("ns-unknown", "unknown-permission", platformRoleRef("weird"), nil)
	// Conditions do not compile.
	createBinding("ns-invalid", "invalid-conditions", platformRoleRef("viewer"),
		[]privatev1.RoleBindingRequirement{{Key: "invalid", Operator: "In", Values: []string{"x"}}})

	// Namespaced Role references: same resolution rules as PlatformRole.
	namespacedRole := &privatev1.Role{Spec: privatev1.RoleSpec{Permissions: []string{"cluster.list"}}}
	namespacedRole.Name = "namespaced-viewer"
	namespacedRole.Namespace = "ns-roleref"
	namespacedRole.SetGroupVersionKind(privatev1.GroupVersion.WithKind("Role"))
	if err := stores.Roles.Create(context.Background(), namespacedRole); err != nil {
		t.Fatal(err)
	}
	roleRef := privatev1.RoleRef{Kind: "Role", Name: "namespaced-viewer", APIGroup: privatev1.GroupVersion.Group}
	// Effective namespaced role, in the role's own namespace.
	createBinding("ns-roleref", "role-active", roleRef, nil)
	// Role in another namespace: missing from this namespace's map.
	createBinding("ns-roleref-missing", "role-dangling", roleRef, nil)

	if err := authorizer.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}

	bindings, generation := authorizer.BindingsForSubject("alice@example.com")
	if generation == 0 {
		t.Fatal("generation = 0, want a positive snapshot generation")
	}

	want := map[string][]string{
		"active":      {"cluster.get"},
		"conditioned": {"cluster.get"},
		"role-active": {"cluster.list"},
	}
	if len(bindings) != len(want) {
		t.Fatalf("bindings = %d (%v), want %d effective entries", len(bindings), bindingNames(bindings), len(want))
	}
	for _, binding := range bindings {
		expected, ok := want[binding.Name]
		if !ok {
			t.Errorf("binding %q appears in the index but grants nothing; only effective bindings may be served", binding.Name)
			continue
		}
		if len(binding.Permissions) != len(expected) {
			t.Errorf("%s: Permissions = %v, want %v", binding.Name, binding.Permissions, expected)
		} else {
			for i, permission := range binding.Permissions {
				if permission != expected[i] {
					t.Errorf("%s: Permissions[%d] = %q, want %q", binding.Name, i, permission, expected[i])
				}
			}
		}
		delete(want, binding.Name)
	}
	for name := range want {
		t.Errorf("missing effective binding %q", name)
	}
}

func bindingNames(bindings []ResolvedBinding) []string {
	names := make([]string, 0, len(bindings))
	for _, binding := range bindings {
		names = append(names, binding.Name)
	}
	return names
}

// TestSnapshotMatchesEnforcedPolicy stops the served index and enforcement
// from drifting apart: for unconditional bindings, every served entry is
// allowed by Cedar for each of its permissions in its namespace, and a
// denied subject has no served entries.
func TestSnapshotMatchesEnforcedPolicy(t *testing.T) {
	stores, authorizer := newTestAuthorizer(t)

	role := &privatev1.PlatformRole{Spec: privatev1.PlatformRoleSpec{Permissions: []string{"cluster.get", "cluster.list"}}}
	role.Name = "viewer"
	role.SetGroupVersionKind(privatev1.GroupVersion.WithKind("PlatformRole"))
	if err := stores.PlatformRoles.Create(context.Background(), role); err != nil {
		t.Fatal(err)
	}
	binding := &privatev1.RoleBinding{
		Spec: privatev1.RoleBindingSpec{
			Subject: "alice@example.com",
			RoleRef: privatev1.RoleRef{Kind: "PlatformRole", Name: "viewer", APIGroup: privatev1.GroupVersion.Group},
		},
	}
	binding.Name = "active"
	binding.Namespace = "project-a"
	binding.SetGroupVersionKind(privatev1.GroupVersion.WithKind("RoleBinding"))
	if err := stores.RoleBindings.Create(context.Background(), binding); err != nil {
		t.Fatal(err)
	}
	dangling := &privatev1.RoleBinding{
		Spec: privatev1.RoleBindingSpec{
			Subject: "bob@example.com",
			RoleRef: privatev1.RoleRef{Kind: "PlatformRole", Name: "missing", APIGroup: privatev1.GroupVersion.Group},
		},
	}
	dangling.Name = "dangling"
	dangling.Namespace = "project-b"
	dangling.SetGroupVersionKind(privatev1.GroupVersion.WithKind("RoleBinding"))
	if err := stores.RoleBindings.Create(context.Background(), dangling); err != nil {
		t.Fatal(err)
	}

	if err := authorizer.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}

	for _, subject := range []string{"alice@example.com", "bob@example.com"} {
		bindings, _ := authorizer.BindingsForSubject(subject)
		for _, binding := range bindings {
			for _, permission := range binding.Permissions {
				action, known := actionForPermission(permission)
				if !known {
					t.Fatalf("unknown permission %q in snapshot", permission)
				}
				allowed, err := authorizer.Authorize(context.Background(), subject, action, binding.Namespace)
				if err != nil {
					t.Fatalf("Authorize(%s, %s, %s): %v", subject, action, binding.Namespace, err)
				}
				if !allowed {
					t.Errorf("binding %s/%s is served but Cedar denies %s; index and enforcement disagree",
						binding.Namespace, binding.Name, action)
				}
			}
		}
		if subject == "bob@example.com" && len(bindings) != 0 {
			t.Errorf("bob has %d served entries, want 0 for a subject with only a dangling binding", len(bindings))
		}
	}
}

func TestSnapshotGenerationBumpsOnReload(t *testing.T) {
	stores, authorizer := newTestAuthorizer(t)
	seedClusterGetBinding(t, stores, "project-a", nil)

	_, before := authorizer.BindingsForSubject("alice@example.com")
	binding := &privatev1.RoleBinding{
		Spec: privatev1.RoleBindingSpec{
			Subject: "carol@example.com",
			RoleRef: privatev1.RoleRef{Kind: "PlatformRole", Name: "cluster-viewer", APIGroup: privatev1.GroupVersion.Group},
		},
	}
	binding.Name = "carol-viewer"
	binding.Namespace = "project-a"
	binding.SetGroupVersionKind(privatev1.GroupVersion.WithKind("RoleBinding"))
	if err := stores.RoleBindings.Create(context.Background(), binding); err != nil {
		t.Fatal(err)
	}
	if err := authorizer.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}

	bindings, after := authorizer.BindingsForSubject("carol@example.com")
	if after <= before {
		t.Fatalf("generation = %d, want > %d after reload", after, before)
	}
	if len(bindings) != 1 {
		t.Fatalf("bindings for carol = %d, want 1 after reload", len(bindings))
	}
}

func TestReloadKeepsPreviousSnapshotOnFailure(t *testing.T) {
	stores, authorizer := newTestAuthorizer(t)
	seedClusterGetBinding(t, stores, "project-a", nil)
	if err := authorizer.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	before, generation := authorizer.BindingsForSubject("alice@example.com")
	if len(before) != 1 {
		t.Fatalf("bindings = %d, want 1", len(before))
	}

	// Break the stores; the next reload must fail and keep the snapshot.
	authorizer.stores = failingStores(t)

	if err := authorizer.Reload(context.Background()); err == nil {
		t.Fatal("Reload with broken stores = nil error, want failure")
	}
	after, afterGeneration := authorizer.BindingsForSubject("alice@example.com")
	if len(after) != 1 || afterGeneration != generation {
		t.Fatalf("snapshot after failed reload = %d bindings, generation %d; want unchanged (%d, %d)",
			len(after), afterGeneration, 1, generation)
	}
}

// TestAuthorizationRequiresNoStoreAccess proves enforcement reads only the
// snapshot: after a reload, the stores may disappear without affecting
// authorization decisions or the served index.
func TestAuthorizationRequiresNoStoreAccess(t *testing.T) {
	stores, authorizer := newTestAuthorizer(t)
	seedClusterGetBinding(t, stores, "project-a", nil)
	if err := authorizer.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	allowed, err := authorizer.Authorize(context.Background(), "alice@example.com", GetCluster, "project-a")
	if err != nil || !allowed {
		t.Fatalf("Authorize before arming = %t, %v; want allow", allowed, err)
	}

	authorizer.stores = failingStores(t)

	bindings, _ := authorizer.BindingsForSubject("alice@example.com")
	if len(bindings) != 1 {
		t.Fatalf("bindings = %d, want 1 with stores failing", len(bindings))
	}
	allowed, err = authorizer.Authorize(context.Background(), "alice@example.com", GetCluster, "project-a")
	if err != nil || !allowed {
		t.Fatalf("Authorize with stores failing = %t, %v; want allow from the snapshot", allowed, err)
	}
	admitted, err := authorizer.HasNamespacePermission(context.Background(), "alice@example.com", GetCluster, "project-a")
	if err != nil || !admitted {
		t.Fatalf("HasNamespacePermission with stores failing = %t, %v; want allow from the snapshot", admitted, err)
	}
}

func TestNilAuthorizerFailsClosed(t *testing.T) {
	var authorizer *Authorizer
	bindings, generation := authorizer.BindingsForSubject("alice@example.com")
	if bindings != nil {
		t.Errorf("bindings = %v, want nil for a nil authorizer", bindings)
	}
	if generation != 0 {
		t.Errorf("generation = %d, want 0 for a nil authorizer", generation)
	}
}

// failingStores returns Stores whose every operation errors, for tests
// that must prove no store access happens on a code path.
func failingStores(t *testing.T) Stores {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := privatev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	stores, err := NewStores(func(resourceType string, scheme *runtime.Scheme, gvk runtimeschema.GroupVersionKind) (storage.ResourceStore, error) {
		return failingStore{err: errors.New("store unavailable")}, nil
	}, scheme)
	if err != nil {
		t.Fatal(err)
	}
	return stores
}

type failingStore struct {
	err error
}

func (s failingStore) Create(context.Context, client.Object) error                { return s.err }
func (s failingStore) Get(context.Context, string, string) (client.Object, error) { return nil, s.err }
func (s failingStore) List(context.Context, storage.ListOptions) (client.ObjectList, error) {
	return nil, s.err
}
func (s failingStore) Update(context.Context, client.Object) error  { return s.err }
func (s failingStore) Delete(context.Context, string, string) error { return s.err }
func (s failingStore) Watch(context.Context, storage.ListOptions, string) (<-chan storage.ResourceEvent, func(), error) {
	return nil, nil, s.err
}
