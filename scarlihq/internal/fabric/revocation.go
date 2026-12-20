package fabric

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

// Revocation effect (v21.4 slice C). Identity revocation (nodeidentity
// QUARANTINE) already refuses new observations and new work. This layer
// gives revocation its effect on work already placed on the node, under an
// explicit operator policy, with an audit record per affected allocation.
// It never releases capacity itself: releases stay with the single
// ledger's trusted transition path (governor confirmation).

// RevocationPolicy decides what happens to running work on a revoked node.
type RevocationPolicy string

const (
	// RevocationStop asks the stopper to stop every live allocation.
	RevocationStop RevocationPolicy = "stop"
	// RevocationMarkOnly records the revocation against live allocations
	// without stopping them (operator drains manually).
	RevocationMarkOnly RevocationPolicy = "mark-only"
)

// ParseRevocationPolicy is fail-closed: unknown values are an error, the
// empty value means the safer explicit choice must be made by the caller.
func ParseRevocationPolicy(s string) (RevocationPolicy, error) {
	switch RevocationPolicy(s) {
	case RevocationStop, RevocationMarkOnly:
		return RevocationPolicy(s), nil
	default:
		return "", fmt.Errorf("fabric: unknown revocation policy %q (want stop or mark-only)", s)
	}
}

// LiveWork is one allocation placed on a node.
type LiveWork struct {
	AllocationID string
	NodeID       string
	State        string // allocation state vocabulary
	LeaseExpiry  time.Time
}

// liveStates are states with work or capacity held on the node.
var liveStates = map[string]bool{
	"RESERVED": true, "STARTING": true, "READY": true, "RUNNING": true,
}

// WorkLister lists allocations (the ledger adapter).
type WorkLister interface {
	ListLiveWork(ctx context.Context) ([]LiveWork, error)
}

// WorkStopper stops one allocation's workload (the lifecycle adapter).
type WorkStopper interface {
	StopWork(ctx context.Context, allocationID, reason string) error
}

// RevocationAudit receives one record per affected allocation. Records
// carry no secrets, only IDs, policy and outcome.
type RevocationAudit interface {
	RecordRevocation(nodeID, allocationID string, policy RevocationPolicy, outcome string)
}

// RevocationReport summarises one Apply pass.
type RevocationReport struct {
	NodeID  string
	Policy  RevocationPolicy
	Stopped []string
	Marked  []string
	Failed  map[string]error
}

// RevocationEffector applies revocation to live work.
type RevocationEffector struct {
	Lister  WorkLister
	Stopper WorkStopper // required for RevocationStop
	Audit   RevocationAudit
}

// Apply acts on every live allocation on nodeID. Other nodes and terminal
// states are untouched. A stop failure is reported per allocation and
// does not stop the rest of the pass; the caller must treat Failed as
// "revocation incomplete" and retry/escalate, never as success.
func (e *RevocationEffector) Apply(ctx context.Context, nodeID string, policy RevocationPolicy) (RevocationReport, error) {
	report := RevocationReport{NodeID: nodeID, Policy: policy, Failed: map[string]error{}}
	if nodeID == "" {
		return report, errors.New("fabric: revocation node id is required")
	}
	if _, err := ParseRevocationPolicy(string(policy)); err != nil {
		return report, err
	}
	if e.Lister == nil {
		return report, errors.New("fabric: revocation work lister is required")
	}
	if policy == RevocationStop && e.Stopper == nil {
		return report, errors.New("fabric: revocation stop policy requires a work stopper")
	}
	work, err := e.Lister.ListLiveWork(ctx)
	if err != nil {
		return report, err
	}
	sort.Slice(work, func(i, j int) bool { return work[i].AllocationID < work[j].AllocationID })
	for _, item := range work {
		if item.NodeID != nodeID || !liveStates[item.State] {
			continue
		}
		switch policy {
		case RevocationMarkOnly:
			report.Marked = append(report.Marked, item.AllocationID)
			e.audit(nodeID, item.AllocationID, policy, "marked")
		case RevocationStop:
			if err := e.Stopper.StopWork(ctx, item.AllocationID, "node revoked: "+nodeID); err != nil {
				report.Failed[item.AllocationID] = err
				e.audit(nodeID, item.AllocationID, policy, "stop-failed")
				continue
			}
			report.Stopped = append(report.Stopped, item.AllocationID)
			e.audit(nodeID, item.AllocationID, policy, "stopped")
		}
	}
	return report, nil
}

func (e *RevocationEffector) audit(nodeID, allocationID string, policy RevocationPolicy, outcome string) {
	if e.Audit != nil {
		e.Audit.RecordRevocation(nodeID, allocationID, policy, outcome)
	}
}

// GuardNewWork refuses new work for a node that is not ACTIVE — the
// revocation gate every placement path must pass (defense in depth under
// the registry admission guard).
func GuardNewWork(status NodeStatusSource, nodeID string) error {
	if status == nil || nodeID == "" || !status.NodeActive(nodeID) {
		return fmt.Errorf("%w (node %s)", ErrNodeQuarantined, nodeID)
	}
	return nil
}
