package authz

import (
	"fmt"

	"github.com/cedar-policy/cedar-go"
)

// entitiesForSubject builds the Cedar entity set for one principal from
// the authorization snapshot: the user entity with one NamespaceRole
// parent per effective binding. It reads no stores, so the entity
// parents, the served binding list, and the evaluated policy set always
// come from the same snapshot generation.
func entitiesForSubject(email string, bindings []ResolvedBinding) cedar.EntityMap {
	userUID := cedar.NewEntityUID("User", cedar.String(email))
	entities := cedar.EntityMap{
		userUID: {
			UID:        userUID,
			Parents:    cedar.NewEntityUIDSet(),
			Attributes: cedar.NewRecord(nil),
			Tags:       cedar.NewRecord(nil),
		},
	}
	parents := make([]cedar.EntityUID, 0, len(bindings))
	seenNamespaces := make(map[string]struct{})
	for _, binding := range bindings {
		namespaceUID := cedar.NewEntityUID("Namespace", cedar.String(binding.Namespace))
		if _, seen := seenNamespaces[binding.Namespace]; !seen {
			seenNamespaces[binding.Namespace] = struct{}{}
			entities[namespaceUID] = cedar.Entity{
				UID:        namespaceUID,
				Parents:    cedar.NewEntityUIDSet(),
				Attributes: cedar.NewRecord(nil),
				Tags:       cedar.NewRecord(nil),
			}
		}

		roleUID := cedar.NewEntityUID("NamespaceRole", cedar.String(fmt.Sprintf("%s/%s/%s", binding.Namespace, binding.RoleRef.Name, binding.Name)))
		entities[roleUID] = cedar.Entity{
			UID:        roleUID,
			Parents:    cedar.NewEntityUIDSet(namespaceUID),
			Attributes: cedar.NewRecord(nil),
			Tags:       cedar.NewRecord(nil),
		}
		parents = append(parents, roleUID)
	}
	entities[userUID] = cedar.Entity{
		UID:        userUID,
		Parents:    cedar.NewEntityUIDSet(parents...),
		Attributes: cedar.NewRecord(nil),
		Tags:       cedar.NewRecord(nil),
	}
	return entities
}
