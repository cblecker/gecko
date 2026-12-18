package authz

import (
	"context"
	"fmt"
	"testing"

	"github.com/cedar-policy/cedar-go"
	"github.com/go-logr/logr"

	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage"
	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage/memory"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	"k8s.io/apimachinery/pkg/runtime"
	runtimeschema "k8s.io/apimachinery/pkg/runtime/schema"
)

// seedHeavyCaller seeds one PlatformRole and `bindings` bindings for one
// subject, each in its own namespace, then reloads once.
func seedHeavyCaller(b *testing.B, bindings int) *Authorizer {
	b.Helper()
	scheme := runtime.NewScheme()
	if err := privatev1.AddToScheme(scheme); err != nil {
		b.Fatal(err)
	}
	stores, err := NewStores(func(resourceType string, scheme *runtime.Scheme, gvk runtimeschema.GroupVersionKind) (storage.ResourceStore, error) {
		return memory.NewMemoryStore(resourceType, scheme, gvk), nil
	}, scheme)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	role := &privatev1.PlatformRole{Spec: privatev1.PlatformRoleSpec{Permissions: []string{"cluster.get"}}}
	role.Name = "cluster-viewer"
	role.SetGroupVersionKind(privatev1.GroupVersion.WithKind("PlatformRole"))
	if err := stores.PlatformRoles.Create(ctx, role); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < bindings; i++ {
		binding := &privatev1.RoleBinding{
			Spec: privatev1.RoleBindingSpec{
				Subject: "heavy@example.com",
				RoleRef: privatev1.RoleRef{Kind: "PlatformRole", Name: "cluster-viewer", APIGroup: privatev1.GroupVersion.Group},
			},
		}
		binding.Name = fmt.Sprintf("b-%05d", i)
		binding.Namespace = fmt.Sprintf("project-%05d", i)
		binding.SetGroupVersionKind(privatev1.GroupVersion.WithKind("RoleBinding"))
		if err := stores.RoleBindings.Create(ctx, binding); err != nil {
			b.Fatal(err)
		}
	}
	authorizer, err := NewAuthorizer(ctx, stores, logr.Discard())
	if err != nil {
		b.Fatal(err)
	}
	return authorizer
}

// BenchmarkViewForHeavyCaller measures the per-request entity-graph
// construction for a 5,000-binding caller (one build per list request
// with request-local view reuse).
func BenchmarkViewForHeavyCaller(b *testing.B) {
	authorizer := seedHeavyCaller(b, 5000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := authorizer.ViewFor("heavy@example.com"); !ok {
			b.Fatal("no view")
		}
	}
}

// BenchmarkListAuthorizationHeavyCaller measures a namespaced list
// request for a heavy caller: one view build plus one Cedar evaluation
// per candidate object (100 objects), matching the request-local reuse
// in itemFilter.
func BenchmarkListAuthorizationHeavyCaller(b *testing.B) {
	authorizer := seedHeavyCaller(b, 5000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		view, ok := authorizer.ViewFor("heavy@example.com")
		if !ok {
			b.Fatal("no view")
		}
		for j := 0; j < 100; j++ {
			if _, err := authorizer.authorizeWith("heavy@example.com", view, GetCluster, fmt.Sprintf("project-%05d", j), cedar.NewRecord(nil)); err != nil {
				b.Fatal(err)
			}
		}
	}
}
