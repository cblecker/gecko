package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/openshift-online/gecko/orlop/pkg/apiserver"
	"github.com/openshift-online/gecko/orlop/pkg/apiserver/constants"
	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage"
	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage/memory"
	"github.com/openshift-online/gecko/orlop/pkg/apiserver/types"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"
	"github.com/openshift-online/gecko/platform-api/pkg/authn"
	"github.com/openshift-online/gecko/platform-api/pkg/authz"
	"github.com/openshift-online/gecko/platform-api/pkg/selfsubjectbindings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	runtimeschema "k8s.io/apimachinery/pkg/runtime/schema"
)

//nolint:kubeapilinter // Test-only HTTP harness, not a serialized API type.
type selfSubjectBindingsTestServer struct {
	apiPrefix   string
	request     func(email, method, path string) (int, string)
	reload      func(t *testing.T)
	seedBinding func(t *testing.T, namespace, name, subject string, conditions []privatev1.RoleBindingRequirement)
}

func TestPublicSelfSubjectBindingsList(t *testing.T) {
	server := newSelfSubjectBindingsTestServer(t)

	status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings")
	if status != http.StatusOK {
		t.Fatalf("bob list = %d, want 200: %s", status, body)
	}
	list := decodeListResponse(t, body)
	items, ok := list["items"].([]any)
	if !ok {
		t.Fatalf("list items = %#v", list["items"])
	}
	byNamespace := map[string]map[string]any{}
	for _, raw := range items {
		entry, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("item = %#v", raw)
		}
		metadata, ok := entry["metadata"].(map[string]any)
		if !ok {
			t.Fatalf("item has no metadata: %v", entry)
		}
		namespace, _ := metadata["namespace"].(string)
		byNamespace[namespace] = entry
	}

	// bob sees exactly his three live bindings, not alice's and not his
	// dangling one: a binding that grants nothing is not served.
	want := map[string]bool{
		"customer-project": true, "global-project": true,
		"nameonly-project": true, "dangling-project": false,
		"alice-only-project": false,
	}
	for namespace, present := range want {
		_, found := byNamespace[namespace]
		if found != present {
			t.Errorf("namespace %q present = %t, want %t", namespace, found, present)
		}
	}
	if len(byNamespace) != len(items) {
		t.Fatalf("duplicate entries in list: %v", items)
	}

	// Unconditioned binding: permissions resolved, no conditions key.
	assertPermissions(t, entryStatus(t, byNamespace["global-project"]), []string{"cluster.get", "cluster.list"})
	if _, has := entrySpec(t, byNamespace["global-project"])["conditions"]; has {
		t.Errorf("global-project unexpectedly carries conditions: %v", entrySpec(t, byNamespace["global-project"])["conditions"])
	}

	// Region-conditioned binding: conditions verbatim in spec.
	assertPermissions(t, entryStatus(t, byNamespace["customer-project"]), []string{"cluster.get", "cluster.list"})
	conditional := entrySpec(t, byNamespace["customer-project"])
	conditions, ok := conditional["conditions"].([]any)
	if !ok || len(conditions) != 1 {
		t.Fatalf("customer-project conditions = %v, want exactly one requirement", conditional["conditions"])
	}
	cond, _ := conditions[0].(map[string]any)
	if key, _ := cond["key"].(string); key != "region" {
		t.Errorf("customer-project condition key = %v, want region", cond["key"])
	}
	if values, ok := cond["values"].([]any); !ok || len(values) != 1 || values[0] != "us-east1" {
		t.Errorf("customer-project condition values = %v, want [us-east1]", cond["values"])
	}

	// Dangling role: the entry is absent — a binding whose policy failed
	// to install grants nothing and is not served.
	if _, has := byNamespace["dangling-project"]; has {
		t.Error("dangling-project entry served; ineffective bindings must be omitted")
	}

	// Name-keyed binding: conditions verbatim, region independent.
	nameonly := entrySpec(t, byNamespace["nameonly-project"])
	conditions, ok = nameonly["conditions"].([]any)
	if !ok || len(conditions) != 1 {
		t.Fatalf("nameonly-project conditions = %v", nameonly["conditions"])
	}
	cond, _ = conditions[0].(map[string]any)
	if key, _ := cond["key"].(string); key != "name" {
		t.Errorf("nameonly-project condition key = %v, want name", cond["key"])
	}
	assertPermissions(t, entryStatus(t, byNamespace["nameonly-project"]), []string{"cluster.get", "cluster.list"})

	// Entry identity: metadata.name is the binding name, namespace the project.
	metadata := byNamespace["customer-project"]["metadata"].(map[string]any)
	if name, _ := metadata["name"].(string); name != "bob-customer" {
		t.Errorf("customer-project binding name = %v, want bob-customer", metadata["name"])
	}
}

func TestPublicSelfSubjectBindingsIsolationAndVerbs(t *testing.T) {
	server := newSelfSubjectBindingsTestServer(t)

	// alice sees only her own binding.
	status, body := server.request("alice@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings")
	if status != http.StatusOK {
		t.Fatalf("alice list = %d, want 200: %s", status, body)
	}
	for _, raw := range decodeListResponse(t, body)["items"].([]any) {
		entry, _ := raw.(map[string]any)
		metadata, _ := entry["metadata"].(map[string]any)
		if ns, _ := metadata["namespace"].(string); ns != "alice-only-project" {
			t.Fatalf("alice list unexpectedly contains namespace %q", ns)
		}
	}

	// Unauthenticated requests are rejected.
	if status, body := server.request("", http.MethodGet, server.apiPrefix+"/selfsubjectbindings"); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated list = %d, want 401: %s", status, body)
	}
	// Mutations are rejected.
	if status, body := server.request("bob@example.com", http.MethodPost, server.apiPrefix+"/selfsubjectbindings"); status != http.StatusForbidden {
		t.Fatalf("create = %d, want 403: %s", status, body)
	}
	// There is no named resource.
	if status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings/bob-global"); status != http.StatusForbidden {
		t.Fatalf("get named = %d, want 403: %s", status, body)
	}
	// There is no namespaced view; namespace paths are rejected.
	if status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/namespaces/customer-project/selfsubjectbindings"); status != http.StatusForbidden {
		t.Fatalf("namespaced list = %d, want 403: %s", status, body)
	}
	// Label and field selectors are rejected with 400 rather than
	// silently ignored (the public router drops fieldSelector) or
	// emptied. Repeated parameters must not hide a filter behind an
	// empty first value.
	if status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings?fieldSelector=metadata.namespace%3Dglobal-project"); status != http.StatusBadRequest {
		t.Fatalf("field selector = %d, want 400: %s", status, body)
	}
	if status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings?labelSelector=app%3Dx"); status != http.StatusBadRequest {
		t.Fatalf("label selector = %d, want 400: %s", status, body)
	}
	if status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings?fieldSelector=&fieldSelector=metadata.namespace%3Dglobal-project"); status != http.StatusBadRequest {
		t.Fatalf("repeated field selector = %d, want 400: %s", status, body)
	}
	if status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings?labelSelector=&labelSelector=app%3Dx"); status != http.StatusBadRequest {
		t.Fatalf("repeated label selector = %d, want 400: %s", status, body)
	}
	// Shard selectors are rejected for the same fail-closed reason.
	if status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings?shardIndex=0&shardCount=2"); status != http.StatusBadRequest {
		t.Fatalf("shard selector = %d, want 400: %s", status, body)
	}
}

// TestPublicSelfSubjectBindingsReflectsReload proves the list follows the
// authorization snapshot: a binding created after the server starts
// appears once the policy is reloaded, and the served generation changes.
func TestPublicSelfSubjectBindingsReflectsReload(t *testing.T) {
	server := newSelfSubjectBindingsTestServer(t)

	status, body := server.request("carol@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings")
	if status != http.StatusOK {
		t.Fatalf("carol initial list = %d, want 200: %s", status, body)
	}
	before := decodeListResponse(t, body)

	server.seedBinding(t, "carol-project", "carol-viewer", "carol@example.com", nil)
	server.reload(t)

	status, body = server.request("carol@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings")
	if status != http.StatusOK {
		t.Fatalf("carol list after reload = %d, want 200: %s", status, body)
	}
	after := decodeListResponse(t, body)

	items, ok := after["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("items after reload = %v, want exactly one", after["items"])
	}
	entry, _ := items[0].(map[string]any)
	metadata, _ := entry["metadata"].(map[string]any)
	if ns, _ := metadata["namespace"].(string); ns != "carol-project" {
		t.Fatalf("entry namespace = %q, want carol-project", ns)
	}
	assertPermissions(t, entryStatus(t, entry), []string{"cluster.get", "cluster.list"})

	beforeMeta, _ := before["metadata"].(map[string]any)
	afterMeta, _ := after["metadata"].(map[string]any)
	beforeRV, _ := beforeMeta["resourceVersion"].(string)
	afterRV, _ := afterMeta["resourceVersion"].(string)
	if beforeRV == "" || afterRV == "" || beforeRV == afterRV {
		t.Fatalf("resourceVersion %q -> %q, want a changing snapshot generation", beforeRV, afterRV)
	}
}

func TestPublicSelfSubjectBindingsPagination(t *testing.T) {
	server := newSelfSubjectBindingsTestServer(t)

	status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings?limit=1")
	if status != http.StatusOK {
		t.Fatalf("first page = %d, want 200: %s", status, body)
	}
	page := decodeListResponse(t, body)
	pageItems, ok := page["items"].([]any)
	if !ok || len(pageItems) != 1 {
		t.Fatalf("limit=1 items = %v, want exactly one", page["items"])
	}
	listMeta, ok := page["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("list has no metadata: %v", page)
	}
	continueToken, _ := listMeta["continue"].(string)
	if continueToken == "" {
		t.Fatalf("limit=1 list has no continue token: %v", listMeta)
	}
	if remaining, _ := listMeta["remainingItemCount"].(float64); remaining != 2 {
		t.Errorf("first page remainingItemCount = %v, want 2", listMeta["remainingItemCount"])
	}
	status, body = server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings?limit=10&continue="+continueToken)
	if status != http.StatusOK {
		t.Fatalf("second page = %d, want 200: %s", status, body)
	}
	finalMeta, _ := decodeListResponse(t, body)["metadata"].(map[string]any)
	if finalContinue, _ := finalMeta["continue"].(string); finalContinue != "" {
		t.Errorf("final page continue = %q, want empty", finalContinue)
	}
	seen := []string{}
	for _, raw := range decodeListResponse(t, body)["items"].([]any) {
		entry, _ := raw.(map[string]any)
		metadata, _ := entry["metadata"].(map[string]any)
		ns, _ := metadata["namespace"].(string)
		seen = append(seen, ns)
	}
	first, _ := pageItems[0].(map[string]any)
	firstMeta, _ := first["metadata"].(map[string]any)
	seen = append([]string{firstMeta["namespace"].(string)}, seen...)
	for _, want := range []string{"customer-project", "global-project", "nameonly-project"} {
		found := false
		for _, ns := range seen {
			if ns == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("paginated union %v missing %q", seen, want)
		}
	}
}

// TestPublicSelfSubjectBindingsContractWithoutAuthorization pins the
// request contract when Cedar enforcement is off (feature flag
// disabled): same 400/403 answers, list still served.
func TestPublicSelfSubjectBindingsContractWithoutAuthorization(t *testing.T) {
	server := newSelfSubjectBindingsTestServerWithoutAuthorization(t)

	status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings")
	if status != http.StatusOK {
		t.Fatalf("list without authorization = %d, want 200: %s", status, body)
	}
	if items, ok := decodeListResponse(t, body)["items"].([]any); !ok || len(items) != 3 {
		t.Fatalf("items = %v, want bob's 3 live entries", body)
	}
	if status, body := server.request("bob@example.com", http.MethodPost, server.apiPrefix+"/selfsubjectbindings"); status != http.StatusForbidden {
		t.Fatalf("create without authorization = %d, want 403: %s", status, body)
	}
	if status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings/bob-global"); status != http.StatusForbidden {
		t.Fatalf("named get without authorization = %d, want 403: %s", status, body)
	}
	if status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/namespaces/customer-project/selfsubjectbindings"); status != http.StatusForbidden {
		t.Fatalf("namespaced list without authorization = %d, want 403: %s", status, body)
	}
	if status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings?fieldSelector=metadata.namespace%3Dglobal-project"); status != http.StatusBadRequest {
		t.Fatalf("field selector without authorization = %d, want 400: %s", status, body)
	}
	if status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings?labelSelector=app%3Dx"); status != http.StatusBadRequest {
		t.Fatalf("label selector without authorization = %d, want 400: %s", status, body)
	}
	if status, body := server.request("bob@example.com", http.MethodGet, server.apiPrefix+"/selfsubjectbindings?shardIndex=0&shardCount=2"); status != http.StatusBadRequest {
		t.Fatalf("shard selector without authorization = %d, want 400: %s", status, body)
	}
}

func entrySpec(t *testing.T, entry map[string]any) map[string]any {
	t.Helper()
	spec, ok := entry["spec"].(map[string]any)
	if !ok {
		t.Fatalf("entry has no spec: %v", entry)
	}
	return spec
}

func entryStatus(t *testing.T, entry map[string]any) map[string]any {
	t.Helper()
	status, ok := entry["status"].(map[string]any)
	if !ok {
		t.Fatalf("entry has no status: %v", entry)
	}
	return status
}

func assertPermissions(t *testing.T, status map[string]any, want []string) {
	t.Helper()
	permissions, ok := status["permissions"].([]any)
	if !ok {
		t.Fatalf("permissions = %#v, want array", status["permissions"])
	}
	got := make([]string, 0, len(permissions))
	for _, p := range permissions {
		value, ok := p.(string)
		if !ok {
			t.Fatalf("permission entry = %#v, want string", p)
		}
		got = append(got, value)
	}
	gotSet := map[string]bool{}
	for _, p := range got {
		gotSet[p] = true
	}
	for _, expected := range want {
		if !gotSet[expected] {
			t.Fatalf("permissions %v missing %q", got, expected)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("permissions %v, want exactly %v", got, want)
	}
}

func newSelfSubjectBindingsTestServer(t *testing.T) selfSubjectBindingsTestServer {
	t.Helper()
	return newSelfSubjectBindingsTestServerWithMiddleware(t, func(authorizer *authz.Authorizer, logger logr.Logger, publicResources func() []types.ResourceInfo) []func(http.Handler) http.Handler {
		return []func(http.Handler) http.Handler{
			authn.Middleware(authn.Config{}),
			authz.Middleware(authorizer, logger, publicResources()),
		}
	})
}

// newSelfSubjectBindingsTestServerWithoutAuthorization simulates the
// authorization feature flag disabled: the resource-contract middleware
// runs, Cedar enforcement does not.
func newSelfSubjectBindingsTestServerWithoutAuthorization(t *testing.T) selfSubjectBindingsTestServer {
	t.Helper()
	return newSelfSubjectBindingsTestServerWithMiddleware(t, func(_ *authz.Authorizer, logger logr.Logger, _ func() []types.ResourceInfo) []func(http.Handler) http.Handler {
		return []func(http.Handler) http.Handler{
			authn.Middleware(authn.Config{}),
			authz.SelfSubjectBindingsMiddleware(logger),
		}
	})
}

func newSelfSubjectBindingsTestServerWithMiddleware(
	t *testing.T,
	middlewareChain func(authorizer *authz.Authorizer, logger logr.Logger, publicResources func() []types.ResourceInfo) []func(http.Handler) http.Handler,
) selfSubjectBindingsTestServer {
	t.Helper()
	privatePort := freePublicAPITestPort(t)
	publicPort := freePublicAPITestPort(t)
	privateScheme := getPrivateScheme()
	logger := logr.Discard()

	backingStores := map[runtimeschema.GroupVersionKind]storage.ResourceStore{}
	var storageFactory func(resourceType string, scheme *runtime.Scheme, gvk runtimeschema.GroupVersionKind) (storage.ResourceStore, error)
	storageFactory = func(resourceType string, scheme *runtime.Scheme, gvk runtimeschema.GroupVersionKind) (storage.ResourceStore, error) {
		if store, found := backingStores[gvk]; found {
			return store, nil
		}
		store := storage.ResourceStore(memory.NewMemoryStore(resourceType, scheme, gvk))
		backingStores[gvk] = store
		return store, nil
	}

	stores, err := authz.NewStores(storageFactory, privateScheme)
	if err != nil {
		t.Fatal(err)
	}
	seedPlatformRole(t, stores, "cluster-viewer", []string{"cluster.get", "cluster.list"})
	regionCondition := []privatev1.RoleBindingRequirement{{Key: "region", Operator: "In", Values: []string{"us-east1"}}}
	nameCondition := []privatev1.RoleBindingRequirement{{Key: "name", Operator: "In", Values: []string{"nameonly-project"}}}
	seedRoleBinding(t, stores, "customer-project", "bob-customer", "bob@example.com", "cluster-viewer", regionCondition)
	seedRoleBinding(t, stores, "global-project", "bob-global", "bob@example.com", "cluster-viewer", nil)
	seedRoleBinding(t, stores, "nameonly-project", "bob-nameonly", "bob@example.com", "cluster-viewer", nameCondition)
	// Binding referencing a role that does not exist: visible to bob,
	// permissions empty.
	dangling := &privatev1.RoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: privatev1.GroupVersion.String(), Kind: "RoleBinding"},
		ObjectMeta: metav1.ObjectMeta{Name: "bob-dangling", Namespace: "dangling-project"},
		Spec: privatev1.RoleBindingSpec{
			Subject: "bob@example.com",
			RoleRef: privatev1.RoleRef{Kind: "PlatformRole", Name: "no-such-role", APIGroup: privatev1.GroupVersion.Group},
		},
	}
	dangling.SetGroupVersionKind(privatev1.GroupVersion.WithKind("RoleBinding"))
	if err := stores.RoleBindings.Create(context.Background(), dangling); err != nil {
		t.Fatal(err)
	}
	seedRoleBinding(t, stores, "alice-only-project", "alice-only", "alice@example.com", "cluster-viewer", nil)

	// The authorizer snapshot backs both enforcement and the derived
	// list; build it after seeding.
	authorizer, err := authz.NewAuthorizer(context.Background(), stores, logger)
	if err != nil {
		t.Fatal(err)
	}

	derivedStore := selfsubjectbindings.NewStore(authorizer, logger)
	baseStorageFactory := storageFactory
	storageFactory = func(resourceType string, scheme *runtime.Scheme, gvk runtimeschema.GroupVersionKind) (storage.ResourceStore, error) {
		if gvk == privatev1.GroupVersion.WithKind("SelfSubjectBinding") {
			return derivedStore, nil
		}
		return baseStorageFactory(resourceType, scheme, gvk)
	}

	publicResources := getPublicResources
	server, err := apiserver.New(apiserver.Options{
		Address: "127.0.0.1",
		Private: apiserver.PrivateAPIOptions{
			Port:        privatePort,
			Scheme:      privateScheme,
			Resources:   getPrivateResources(),
			DisableAuth: true,
		},
		Public: apiserver.PublicAPIOptions{
			Enable:     true,
			Address:    "127.0.0.1",
			Port:       publicPort,
			Scheme:     getPublicScheme(),
			Resources:  publicResources(),
			Middleware: middlewareChain(authorizer, logger, publicResources),
		},
		StorageFactory: storageFactory,
		Logger:         logger,
	})
	if err != nil {
		t.Fatal(err)
	}

	runDone := make(chan struct{})
	var runErr error
	go func() {
		runErr = server.Run()
		close(runDone)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			t.Errorf("shutdown API server: %v", err)
		}
		select {
		case <-runDone:
			if runErr != nil {
				t.Errorf("API server stopped with error: %v", runErr)
			}
		case <-ctx.Done():
			t.Errorf("API server did not stop: %v", ctx.Err())
		}
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", publicPort)
	client := &http.Client{Timeout: 3 * time.Second}
	waitForPublicAPITestServer(t, client, baseURL+"/apis", runDone, &runErr)
	return selfSubjectBindingsTestServer{
		apiPrefix: "/apis/gcp.managed.openshift.io/v1",
		reload: func(t *testing.T) {
			t.Helper()
			if err := authorizer.Reload(context.Background()); err != nil {
				t.Fatalf("reload authorization snapshot: %v", err)
			}
		},
		seedBinding: func(t *testing.T, namespace, name, subject string, conditions []privatev1.RoleBindingRequirement) {
			t.Helper()
			seedRoleBinding(t, stores, namespace, name, subject, "cluster-viewer", conditions)
		},
		request: func(email, method, path string) (int, string) {
			t.Helper()
			req, err := http.NewRequestWithContext(context.Background(), method, baseURL+path, bytes.NewReader(nil))
			if err != nil {
				t.Fatalf("create request %s %s: %v", method, path, err)
			}
			if email != "" {
				claims, err := json.Marshal(map[string]any{
					"email":          email,
					"email_verified": true,
				})
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set(constants.HeaderEndpointAPIUserInfo, base64.RawURLEncoding.EncodeToString(claims))
			}
			response, err := client.Do(req)
			if err != nil {
				t.Fatalf("request %s %s: %v", method, path, err)
			}
			t.Cleanup(func() {
				if err := response.Body.Close(); err != nil {
					t.Errorf("close response body: %v", err)
				}
			})
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			return response.StatusCode, string(body)
		},
	}
}
