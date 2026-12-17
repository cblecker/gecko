package authz

import (
	"context"
	"fmt"
)

// HasNamespacePermission reports whether email has a binding in namespace
// whose referenced role grants action. It reads only the authorization
// snapshot, so collection admission matches the same generation the
// policy set and the derived list serve. RoleBinding conditions are
// deliberately not evaluated here: list conditions are applied to each
// returned object.
func (a *Authorizer) HasNamespacePermission(_ context.Context, email string, action Action, namespace string) (bool, error) {
	if email == "" {
		return false, fmt.Errorf("principal is empty")
	}
	if namespace == "" {
		return false, nil
	}
	snapshot := a.snapshot.Load()
	if snapshot == nil {
		return false, nil
	}
	for _, binding := range snapshot.bySubject[email] {
		if binding.Namespace != namespace {
			continue
		}
		for _, permission := range binding.Permissions {
			if bindingAction, known := actionForPermission(permission); known && bindingAction == action {
				return true, nil
			}
		}
	}
	return false, nil
}
