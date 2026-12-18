package selfsubjectbindings

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/go-logr/logr"

	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage"
	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage/memory"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"
	"github.com/openshift-online/gecko/platform-api/pkg/authn"
	"github.com/openshift-online/gecko/platform-api/pkg/authz"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	runtimeschema "k8s.io/apimachinery/pkg/runtime/schema"
)

// seedFleet seeds rolebindings at fleet scale: `projects` namespaces, one
// Role per project, `bindingsPerProject` bindings per project spread
// round-robin across subjects, plus `heavyBindings` extra bindings for the
// heavy caller. The authorizer snapshot is built once after seeding.
func seedFleet(b *testing.B, projects, bindingsPerProject int, subjects []string, heavy string, heavyBindings int) (*Store, *authz.Authorizer) {
	b.Helper()
	scheme := runtime.NewScheme()
	if err := privatev1.AddToScheme(scheme); err != nil {
		b.Fatal(err)
	}
	stores, err := authz.NewStores(func(resourceType string, scheme *runtime.Scheme, gvk runtimeschema.GroupVersionKind) (storage.ResourceStore, error) {
		return memory.NewMemoryStore(resourceType, scheme, gvk), nil
	}, scheme)
	if err != nil {
		b.Fatal(err)
	}

	ctx := context.Background()
	role := &privatev1.PlatformRole{Spec: privatev1.PlatformRoleSpec{Permissions: []string{"cluster.get", "cluster.list"}}}
	role.Name = "cluster-viewer"
	role.SetGroupVersionKind(privatev1.GroupVersion.WithKind("PlatformRole"))
	if err := stores.PlatformRoles.Create(ctx, role); err != nil {
		b.Fatal(err)
	}

	ns := func(i int) string { return fmt.Sprintf("project-%05d", i) }
	for i := 0; i < projects; i++ {
		r := &privatev1.Role{
			Spec: privatev1.RoleSpec{Permissions: []string{"cluster.get", "cluster.list"}},
		}
		r.Name = "viewer"
		r.Namespace = ns(i)
		r.SetGroupVersionKind(privatev1.GroupVersion.WithKind("Role"))
		if err := stores.Roles.Create(ctx, r); err != nil {
			b.Fatal(err)
		}
		for j := 0; j < bindingsPerProject; j++ {
			subject := subjects[(i*bindingsPerProject+j)%len(subjects)]
			binding := &privatev1.RoleBinding{
				Spec: privatev1.RoleBindingSpec{
					Subject: subject,
					RoleRef: privatev1.RoleRef{Kind: "Role", Name: "viewer", APIGroup: privatev1.GroupVersion.Group},
				},
			}
			binding.Name = fmt.Sprintf("b-%05d-%d", i, j)
			binding.Namespace = ns(i)
			binding.SetGroupVersionKind(privatev1.GroupVersion.WithKind("RoleBinding"))
			if err := stores.RoleBindings.Create(ctx, binding); err != nil {
				b.Fatal(err)
			}
		}
	}
	// The heavy caller gets heavyBindings bindings, distributed round-robin
	// across the seeded projects.
	for j := 0; j < heavyBindings; j++ {
		binding := &privatev1.RoleBinding{
			Spec: privatev1.RoleBindingSpec{
				Subject: heavy,
				RoleRef: privatev1.RoleRef{Kind: "Role", Name: "viewer", APIGroup: privatev1.GroupVersion.Group},
			},
		}
		binding.Name = fmt.Sprintf("hb-%05d", j)
		binding.Namespace = fmt.Sprintf("project-%05d", j%projects)
		binding.SetGroupVersionKind(privatev1.GroupVersion.WithKind("RoleBinding"))
		if err := stores.RoleBindings.Create(ctx, binding); err != nil {
			b.Fatal(err)
		}
	}

	authorizer, err := authz.NewAuthorizer(ctx, stores, logr.Discard())
	if err != nil {
		b.Fatal(err)
	}
	return NewStore(authorizer, logr.Discard()), authorizer
}

func ctxAs(email string) context.Context {
	return authn.WithUser(context.Background(), email)
}

// fleetShape is the benchmarked fleet: 5,000 projects, 55,000 bindings
// (50,000 spread across 500 subjects plus 5,000 for the heavy caller).
const (
	fleetProjects   = 5000
	fleetSubjects   = 500
	fleetHeavyExtra = 5000
)

func heavyAndSubjectList() (string, []string) {
	subjects := make([]string, fleetSubjects)
	for i := range subjects {
		subjects[i] = fmt.Sprintf("user-%03d@example.com", i)
	}
	return "fleet-admin@example.com", subjects
}

func BenchmarkReloadAtFleetScale(b *testing.B) {
	heavy, subjects := heavyAndSubjectList()
	_, authorizer := seedFleet(b, fleetProjects, 10, subjects, heavy, fleetHeavyExtra)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := authorizer.Reload(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStoreList(b *testing.B) {
	heavy, subjects := heavyAndSubjectList()
	store, _ := seedFleet(b, fleetProjects, 10, subjects, heavy, fleetHeavyExtra)
	checkCount(b, store, heavy, fleetHeavyExtra)
	checkCount(b, store, "user-000@example.com", 100)

	b.Run("typical caller (~100 bindings)", func(b *testing.B) {
		ctx := ctxAs("user-000@example.com")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			list, err := store.List(ctx, storage.ListOptions{})
			if err != nil {
				b.Fatal(err)
			}
			m, err := json.Marshal(list)
			if err != nil {
				b.Fatal(err)
			}
			_ = m
		}
	})
	b.Run("heavy caller (5000 bindings)", func(b *testing.B) {
		ctx := ctxAs(heavy)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			list, err := store.List(ctx, storage.ListOptions{})
			if err != nil {
				b.Fatal(err)
			}
			m, err := json.Marshal(list)
			if err != nil {
				b.Fatal(err)
			}
			_ = m
		}
	})
	b.Run("heavy caller with limit=50", func(b *testing.B) {
		ctx := ctxAs(heavy)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			opts := storage.ListOptions{ListOptions: metav1.ListOptions{Limit: 50}}
			list, err := store.List(ctx, opts)
			if err != nil {
				b.Fatal(err)
			}
			m, err := json.Marshal(list)
			if err != nil {
				b.Fatal(err)
			}
			_ = m
		}
	})
}

func checkCount(b *testing.B, store *Store, email string, want int) {
	b.Helper()
	list, err := store.List(ctxAs(email), storage.ListOptions{})
	if err != nil {
		b.Fatal(err)
	}
	items, ok := list.(*privatev1.SelfSubjectBindingList)
	if !ok {
		b.Fatalf("unexpected list type %T", list)
	}
	if len(items.Items) != want {
		b.Fatalf("seeded %s has %d bindings, want %d", email, len(items.Items), want)
	}
	b.Logf("%s has %d bindings", email, len(items.Items))
}
