package enterprise

import (
	"context"
	"sort"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AutoscaleApplyResult reports the outcome of one scaling reconciliation.
type AutoscaleApplyResult struct {
	Workers int
	Changed int
}

// AutoscaleExecutor applies a desired worker count to actual Worker
// lifecycle. The default Kubernetes implementation wakes Sleeping managed
// Workers or puts excess Running Workers to sleep. Deployments may replace it
// without changing the API.
type AutoscaleExecutor interface {
	Apply(ctx context.Context, policy AutoscalePolicy, metrics AutoscaleMetrics, desired int) (AutoscaleApplyResult, error)
}

// k8sAutoscaleExecutor wakes/sleeps managed Worker CRs in the controller
// namespace so the running worker count converges to the autoscale target.
// Published Workers (WorkerAPIDomain set) are never put to sleep because the
// publication keepalive owns their lifecycle.
type k8sAutoscaleExecutor struct {
	client    client.Client
	namespace string
}

func (e k8sAutoscaleExecutor) Apply(ctx context.Context, policy AutoscalePolicy, _ AutoscaleMetrics, desired int) (AutoscaleApplyResult, error) {
	var list v1beta1.WorkerList
	if err := e.client.List(ctx, &list, client.InNamespace(e.namespace)); err != nil {
		return AutoscaleApplyResult{}, err
	}
	pool := make([]*v1beta1.Worker, 0, len(list.Items))
	for i := range list.Items {
		w := &list.Items[i]
		if !w.DeletionTimestamp.IsZero() || !w.Spec.DesiredContainerMan() {
			continue
		}
		// When any worker is explicitly opted into the autoscale pool, only
		// those workers are managed; otherwise all locally managed Workers are
		// candidates (matching WorkerCounter's namespace-wide count).
		pool = append(pool, w)
	}
	var marked []*v1beta1.Worker
	for _, w := range pool {
		if v := w.Labels["agentteams.io/enterprise-autoscale"]; v == "true" {
			marked = append(marked, w)
		}
	}
	if len(marked) > 0 {
		pool = marked
	}
	sort.Slice(pool, func(i, j int) bool { return pool[i].Name < pool[j].Name })
	if desired < 0 {
		desired = 0
	}
	if desired > len(pool) {
		desired = len(pool)
	}
	// Prefer keeping already-running and published workers running; wake the
	// first sleeping workers until desired is reached, then sleep excess
	// unprotected running workers.
	var running []*v1beta1.Worker
	var sleeping []*v1beta1.Worker
	for _, w := range pool {
		if w.Spec.DesiredState() == "Sleeping" {
			sleeping = append(sleeping, w)
		} else {
			running = append(running, w)
		}
	}
	changed := 0
	toWake := desired - len(running)
	if toWake > 0 && len(sleeping) > 0 {
		if toWake > len(sleeping) {
			toWake = len(sleeping)
		}
		for i := 0; i < toWake; i++ {
			if err := e.setWorkerState(ctx, sleeping[i], "Running"); err != nil {
				return AutoscaleApplyResult{}, err
			}
			changed++
		}
	}
	if toWake < 0 {
		toSleep := -toWake
		// Protect published workers and workers marked keep-awake.
		candidates := make([]*v1beta1.Worker, 0, len(running))
		for i := len(running) - 1; i >= 0; i-- {
			w := running[i]
			if w.Annotations[v1beta1.WorkerAPIDomain] != "" {
				continue
			}
			if w.Labels["agentteams.io/enterprise-autoscale"] == "false" {
				continue
			}
			candidates = append(candidates, w)
		}
		if toSleep > len(candidates) {
			toSleep = len(candidates)
		}
		for i := 0; i < toSleep; i++ {
			if err := e.setWorkerState(ctx, candidates[i], "Sleeping"); err != nil {
				return AutoscaleApplyResult{}, err
			}
			changed++
		}
	}
	runningCount := 0
	for _, w := range pool {
		if w.Spec.DesiredState() != "Sleeping" {
			runningCount++
		}
	}
	return AutoscaleApplyResult{Workers: runningCount, Changed: changed}, nil
}

func (e k8sAutoscaleExecutor) setWorkerState(ctx context.Context, snapshot *v1beta1.Worker, state string) error {
	for attempt := 0; attempt < 3; attempt++ {
		w := snapshot.DeepCopy()
		next := state
		w.Spec.State = &next
		err := e.client.Update(ctx, w)
		if err == nil {
			snapshot.Spec.State = &next
			return nil
		}
		if !apierrors.IsConflict(err) {
			return err
		}
		var latest v1beta1.Worker
		if getErr := e.client.Get(ctx, client.ObjectKey{Name: snapshot.Name, Namespace: snapshot.Namespace}, &latest); getErr != nil {
			return getErr
		}
		snapshot = &latest
	}
	return errorf(409, "Worker 状态并发更新，请重试")
}

// ReconcileAutoscale evaluates the policy and, when enabled, applies the
// desired replica count through the configured executor.
func (s *Service) ReconcileAutoscale(ctx context.Context) (*AutoscaleStatus, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	status, err := s.autoscaleStatus(ctx, state)
	if err != nil {
		return nil, err
	}
	if !status.Policy.Enabled || s.AutoscaleExecutor == nil {
		return status, nil
	}
	metrics := AutoscaleMetrics{ActiveSessions: status.ActiveSessions, ActiveRequests: status.ActiveRequests}
	result, err := s.AutoscaleExecutor.Apply(ctx, status.Policy, metrics, status.DesiredWorkers)
	if err != nil {
		return nil, err
	}
	status.Workers = result.Workers
	status.Applied = true
	status.Scaled = result.Changed
	return status, nil
}

// RunAutoscaleLoop periodically reconciles the autoscale policy until ctx is
// cancelled. Intervals below the configured ScaleIntervalSeconds are skipped.
func (s *Service) RunAutoscaleLoop(ctx context.Context) {
	last := time.Time{}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			policy := s.currentAutoscalePolicy(ctx)
			if !policy.Enabled || policy.ScaleIntervalSeconds < 1 {
				continue
			}
			if !last.IsZero() && now.Sub(last) < time.Duration(policy.ScaleIntervalSeconds)*time.Second {
				continue
			}
			if _, err := s.ReconcileAutoscale(ctx); err == nil {
				last = now
			}
		}
	}
}

func (s *Service) currentAutoscalePolicy(ctx context.Context) AutoscalePolicy {
	state, err := s.cachedState(ctx)
	if err != nil || state == nil {
		return AutoscalePolicy{}
	}
	return state.Autoscale
}
