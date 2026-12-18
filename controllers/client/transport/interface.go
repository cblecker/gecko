package transport

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ResourceKey returns the identity key used in ResourceStatuses for a given resource.
// Format: "{group}/{version}/{resource}/{namespace}/{name}"
func ResourceKey(group, version, resource, namespace, name string) string {
	return fmt.Sprintf("%s/%s/%s/%s/%s", group, version, resource, namespace, name)
}

// ResourceRef identifies a Kubernetes object on a management cluster.
type ResourceRef struct {
	Group     string
	Version   string
	Resource  string
	Namespace string
	Name      string
}

// Key returns the identity key used in ResourceStatuses for the object.
func (r ResourceRef) Key() string {
	return ResourceKey(r.Group, r.Version, r.Resource, r.Namespace, r.Name)
}

// Status holds the status read back from the transport after applying resources.
type Status struct {
	// Conditions contains top-level conditions (Applied, Available, etc.).
	Conditions []metav1.Condition
	// ResourceStatuses contains statusFeedback values keyed by resource identity then by field name.
	// Key format: "{group}/{version}/{resource}/{namespace}/{name}"
	// Every ReadDesire registered for the groupKey has a key here, even before
	// any status was reported for it (the inner map is then empty): key presence
	// is how a caller tells a registered read target from an unknown resource.
	ResourceStatuses map[string]map[string]string
	// ObservedAbsent lists read targets whose latest read found no live object,
	// keyed like ResourceStatuses. A status only counts as the latest read when
	// it reflects the current ReadDesire spec revision and reports a successful
	// read; a target that was never registered, has no status yet, was read
	// with an error, or still exists is not included.
	ObservedAbsent []string
	// Stale is true when an expected status document is missing or does not yet
	// reflect the most recently written spec. Callers should requeue sooner and
	// avoid trusting condition values until Stale becomes false. Read-only
	// targets registered by Observe are excluded: their status may never arrive,
	// and is simply empty in ResourceStatuses until it does.
	Stale bool
}

// DeleteStatus holds the aggregated status of delete operations.
type DeleteStatus struct {
	// AllSuccessful is true when all DeleteDesires have Successful=True condition.
	AllSuccessful bool
	// PendingCount is the number of DeleteDesires without Successful=True.
	PendingCount int
	// TotalCount is the total number of DeleteDesires found.
	TotalCount int
	// ApplyDesiresCount is the number of ApplyDesires still present.
	// When > 0, Delete() must be called (or re-called) to enqueue deletion;
	// Delete only converts resources that still have ApplyDesires.
	ApplyDesiresCount int
	// FailedCount is the number of DeleteDesires whose status reports an
	// explicit deletion failure (kube API error, pre-check failure, or a
	// degraded sync), as opposed to still waiting for the object to disappear.
	FailedCount int
	// Failures holds the details of the first few failed deletions. It is
	// capped by the transport implementation; FailedCount carries the total.
	Failures []DeleteFailure
	// PendingResources identifies the resources whose DeleteDesires have not
	// yet reported Successful=True, in the same format as ResourceStatuses
	// keys ("{group}/{version}/{resource}/{namespace}/{name}"). It is capped
	// by the transport implementation; PendingCount carries the total.
	PendingResources []string
}

// DeleteFailure describes one resource whose deletion failed on the target
// cluster, as reported by kube-applier-gcp.
type DeleteFailure struct {
	// Resource identifies the failed resource, in the same format as
	// ResourceStatuses keys ("{group}/{version}/{resource}/{namespace}/{name}").
	Resource string
	// Reason is the kube-applier-gcp failure reason (e.g. KubeAPIError).
	Reason string
	// Message is the kube-applier-gcp failure message.
	Message string
}

// Client abstracts the transport layer for delivering resources to management clusters.
type Client interface {
	// Apply creates or updates resources on the target cluster and returns current status.
	Apply(ctx context.Context, targetCluster, groupKey string, manifests [][]byte) (*Status, error)
	// Observe registers read-only targets for the given groupKey: objects that
	// another component owns and creates, whose status is reported in
	// ResourceStatuses but which are never applied or deleted by Gecko.
	// Registration is idempotent. Delete leaves the targets alone; they are
	// released by ReleaseObserved.
	Observe(ctx context.Context, targetCluster, groupKey string, refs []ResourceRef) error
	// GetStatus compares the expected Desire documents in the specs database
	// with the statuses currently available for the given groupKey.
	GetStatus(ctx context.Context, targetCluster, groupKey string) (*Status, error)
	// ReleaseObserved removes the read-only targets registered by Observe for the
	// given groupKey. Targets of resources that are still applied are left alone,
	// so it is safe to call at any point of a deletion, including when nothing was
	// ever applied. It is idempotent.
	ReleaseObserved(ctx context.Context, targetCluster, groupKey string) error
	// Delete removes all resources for the given groupKey from the target cluster.
	// Read-only targets registered by Observe are not touched, see ReleaseObserved.
	Delete(ctx context.Context, targetCluster, groupKey string) error
	// GetDeleteStatus checks the status of delete operations for the given groupKey.
	GetDeleteStatus(ctx context.Context, targetCluster, groupKey string) (*DeleteStatus, error)
	// CleanupDeleteDesires removes DeleteDesire spec documents for the given groupKey.
	// kube-applier-gcp owns cleanup of the corresponding status documents.
	CleanupDeleteDesires(ctx context.Context, targetCluster, groupKey string) error
}
