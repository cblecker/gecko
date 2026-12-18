package authz

import (
	"github.com/cedar-policy/cedar-go"

	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"
)

// ResolvedBinding is one effective RoleBinding as the authorizer resolved
// it while building the enforced policy set: the policy installed, the
// role's complete permission list, and the binding's structured
// requirements. Invalid bindings are skipped and logged during the build;
// they never appear here. Entries are shared read-only state served to
// callers; Permissions and Conditions alias the loaded objects and must
// never be mutated.
type ResolvedBinding struct {
	Namespace   string
	Name        string
	RoleRef     privatev1.RoleRef
	Permissions []string
	Conditions  []privatev1.RoleBindingRequirement
}

// authzSnapshot is one atomically installed view of the authorization
// data: the Cedar policy set enforcement evaluates, the per-subject index
// derived read APIs serve, and the entity parents authorization builds
// principals from. All of it comes from the same store read, so the
// served list and every enforcement decision can never disagree.
type authzSnapshot struct {
	policies   *cedar.PolicySet
	bySubject  map[string][]ResolvedBinding
	generation uint64
}
