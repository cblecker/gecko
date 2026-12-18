package mock

import (
	"context"
	"sync"

	"github.com/openshift-online/gecko/controllers/client/transport"
)

// ApplyCall records arguments from an Apply call.
type ApplyCall struct {
	TargetCluster string
	GroupKey      string
	Manifests     [][]byte
}

// ObserveCall records arguments from an Observe call.
type ObserveCall struct {
	TargetCluster string
	GroupKey      string
	Refs          []transport.ResourceRef
}

// ReleaseObservedCall records arguments from a ReleaseObserved call.
type ReleaseObservedCall struct {
	TargetCluster string
	GroupKey      string
}

// DeleteCall records arguments from a Delete call.
type DeleteCall struct {
	TargetCluster string
	GroupKey      string
}

// CleanupDeleteDesiresCall records arguments from a CleanupDeleteDesires call.
type CleanupDeleteDesiresCall struct {
	TargetCluster string
	GroupKey      string
}

// Client is an in-memory implementation of transport.Client for use in tests.
type Client struct {
	mu sync.RWMutex

	// StatusOverrides allows tests to inject a specific status for Apply/GetStatus calls.
	// Key format: "targetCluster/groupKey".
	StatusOverrides map[string]*transport.Status

	// DeleteStatusOverrides allows tests to inject a specific delete status.
	// Key format: "targetCluster/groupKey".
	DeleteStatusOverrides map[string]*transport.DeleteStatus

	// ApplyCalls records all Apply invocations for test assertions.
	ApplyCalls []ApplyCall

	// ObserveCalls records all Observe invocations.
	ObserveCalls []ObserveCall

	// ObserveErr, if non-nil, is returned by Observe.
	ObserveErr error

	// ReleaseObservedCalls records all ReleaseObserved invocations.
	ReleaseObservedCalls []ReleaseObservedCall

	// ReleaseObservedErr, if non-nil, is returned by ReleaseObserved.
	ReleaseObservedErr error

	// DeleteCalls records all Delete invocations for test assertions.
	DeleteCalls []DeleteCall

	// CleanupDeleteDesiresCalls records all CleanupDeleteDesires invocations.
	CleanupDeleteDesiresCalls []CleanupDeleteDesiresCall

	// DeleteErr, if non-nil, is returned by Delete.
	DeleteErr error

	// CleanupDeleteDesiresErr, if non-nil, is returned by CleanupDeleteDesires.
	CleanupDeleteDesiresErr error

	// observed tracks the refs registered by Observe per "targetCluster/groupKey",
	// mirroring the ReadDesire spec documents the Firestore implementation
	// writes: resource key → confirmed absent (false until ConfirmAbsent marks
	// the target as read with no live object).
	observed map[string]map[string]bool
}

// Ensure Client implements transport.Client.
var _ transport.Client = (*Client)(nil)

// New creates a new in-memory mock Client.
func New() *Client {
	return &Client{
		StatusOverrides:       make(map[string]*transport.Status),
		DeleteStatusOverrides: make(map[string]*transport.DeleteStatus),
	}
}

func storeKey(targetCluster, groupKey string) string {
	return targetCluster + "/" + groupKey
}

// Apply records the call and returns any configured status override.
func (c *Client) Apply(ctx context.Context, targetCluster, groupKey string, manifests [][]byte) (*transport.Status, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.ApplyCalls = append(c.ApplyCalls, ApplyCall{
		TargetCluster: targetCluster,
		GroupKey:      groupKey,
		Manifests:     manifests,
	})

	key := storeKey(targetCluster, groupKey)
	if override, ok := c.StatusOverrides[key]; ok {
		return override, nil
	}
	return &transport.Status{}, nil
}

// Observe records the call and registers the refs, mirroring the ReadDesire
// spec documents the Firestore implementation writes: GetStatus reports the
// refs until ReleaseObserved removes them.
func (c *Client) Observe(ctx context.Context, targetCluster, groupKey string, refs []transport.ResourceRef) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.ObserveCalls = append(c.ObserveCalls, ObserveCall{
		TargetCluster: targetCluster,
		GroupKey:      groupKey,
		Refs:          refs,
	})
	if c.ObserveErr != nil {
		return c.ObserveErr
	}
	if c.observed == nil {
		c.observed = make(map[string]map[string]bool)
	}
	key := storeKey(targetCluster, groupKey)
	if c.observed[key] == nil {
		c.observed[key] = make(map[string]bool)
	}
	for _, ref := range refs {
		if _, ok := c.observed[key][ref.Key()]; !ok {
			c.observed[key][ref.Key()] = false
		}
	}
	return nil
}

// ConfirmAbsent marks refs as confirmed absent: GetStatus reports them in
// ObservedAbsent, as kube-applier-gcp does after a successful read of the
// current desire revision found no live object. The refs must already be
// registered by Observe.
func (c *Client) ConfirmAbsent(targetCluster, groupKey string, refs []transport.ResourceRef) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.observed == nil {
		c.observed = make(map[string]map[string]bool)
	}
	key := storeKey(targetCluster, groupKey)
	if c.observed[key] == nil {
		c.observed[key] = make(map[string]bool)
	}
	for _, ref := range refs {
		c.observed[key][ref.Key()] = true
	}
}

// ReleaseObserved records the call, removes the registered refs and their
// absence confirmations (like the Firestore implementation, so a later Observe
// starts over), and returns any configured error. A configured error leaves
// the registrations in place, so the release is retried.
func (c *Client) ReleaseObserved(ctx context.Context, targetCluster, groupKey string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.ReleaseObservedCalls = append(c.ReleaseObservedCalls, ReleaseObservedCall{
		TargetCluster: targetCluster,
		GroupKey:      groupKey,
	})
	if c.ReleaseObservedErr != nil {
		return c.ReleaseObservedErr
	}
	delete(c.observed, storeKey(targetCluster, groupKey))
	return nil
}

// GetStatus returns any configured status override, or a status derived from
// the refs registered by Observe: every registered ref has a key in
// ResourceStatuses, and the refs marked by ConfirmAbsent are reported in
// ObservedAbsent.
func (c *Client) GetStatus(ctx context.Context, targetCluster, groupKey string) (*transport.Status, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	key := storeKey(targetCluster, groupKey)
	if override, ok := c.StatusOverrides[key]; ok {
		return override, nil
	}
	status := &transport.Status{ResourceStatuses: map[string]map[string]string{}}
	for resourceKey, absent := range c.observed[key] {
		status.ResourceStatuses[resourceKey] = map[string]string{}
		if absent {
			status.ObservedAbsent = append(status.ObservedAbsent, resourceKey)
		}
	}
	return status, nil
}

// Delete records the call. Always succeeds.
func (c *Client) Delete(ctx context.Context, targetCluster, groupKey string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.DeleteCalls = append(c.DeleteCalls, DeleteCall{
		TargetCluster: targetCluster,
		GroupKey:      groupKey,
	})
	return c.DeleteErr
}

// GetDeleteStatus returns any configured delete status override, or AllSuccessful=true by default.
func (c *Client) GetDeleteStatus(ctx context.Context, targetCluster, groupKey string) (*transport.DeleteStatus, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	key := storeKey(targetCluster, groupKey)
	if override, ok := c.DeleteStatusOverrides[key]; ok {
		return override, nil
	}
	// Default: deletion complete (no DeleteDesires, no ApplyDesires).
	return &transport.DeleteStatus{AllSuccessful: true, PendingCount: 0, TotalCount: 0, ApplyDesiresCount: 0}, nil
}

// CleanupDeleteDesires records the call and returns any configured error.
func (c *Client) CleanupDeleteDesires(ctx context.Context, targetCluster, groupKey string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.CleanupDeleteDesiresCalls = append(c.CleanupDeleteDesiresCalls, CleanupDeleteDesiresCall{
		TargetCluster: targetCluster,
		GroupKey:      groupKey,
	})
	return c.CleanupDeleteDesiresErr
}

// Reset clears all stored state and recorded calls. Useful between test cases.
func (c *Client) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.StatusOverrides = make(map[string]*transport.Status)
	c.DeleteStatusOverrides = make(map[string]*transport.DeleteStatus)
	c.ApplyCalls = nil
	c.ObserveCalls = nil
	c.ObserveErr = nil
	c.ReleaseObservedCalls = nil
	c.ReleaseObservedErr = nil
	c.DeleteCalls = nil
	c.CleanupDeleteDesiresCalls = nil
	c.DeleteErr = nil
	c.CleanupDeleteDesiresErr = nil
	c.observed = nil
}
