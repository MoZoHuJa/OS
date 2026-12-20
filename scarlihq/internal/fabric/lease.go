package fabric

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

// Lease renewal (v21.4 slice C). Reservation bundles carry a lease with a
// bounded TTL; the governor's reaper expires stale leases. Long-running
// work must therefore renew BEFORE expiry or lose its capacity. This
// renewer is the owner-side loop: it renews live allocations whose lease
// expires inside the renewal window, through the reservation manager's
// owner-checked RenewBundleLease. It never renews an expired lease (that
// capacity is already reclaimable — renewing would resurrect it) and never
// touches terminal work.

// LeaseItem is one allocation's lease as the renewer sees it.
type LeaseItem struct {
	AllocationID string
	State        string
	LeaseExpiry  time.Time
}

// LeaseLister lists allocations with leases (the ledger adapter).
type LeaseLister interface {
	ListLeases(ctx context.Context) ([]LeaseItem, error)
}

// BundleRenewer renews one allocation's whole reservation bundle —
// satisfied by reservation.Manager.RenewBundleLease with the owner's
// token bound by the adapter.
type BundleRenewer interface {
	RenewBundleLease(allocationID string, ttl time.Duration) error
}

// LeaseReport summarises one Tick.
type LeaseReport struct {
	Renewed []string
	Expired []string // already expired: reported, never renewed
	Failed  map[string]error
}

// LeaseRenewer renews leases inside the window before expiry.
type LeaseRenewer struct {
	Clock  Clock
	Lister LeaseLister
	Renew  BundleRenewer
	TTL    time.Duration // renewal TTL, inside reservation policy bounds
	Window time.Duration // renew when expiry is within this window
}

// NewLeaseRenewer validates configuration fail-closed.
func NewLeaseRenewer(clock Clock, lister LeaseLister, renew BundleRenewer, ttl, window time.Duration) (*LeaseRenewer, error) {
	if clock == nil || lister == nil || renew == nil {
		return nil, errors.New("fabric: lease renewer requires clock, lister and renewer")
	}
	if ttl <= 0 || window <= 0 || window >= ttl {
		return nil, fmt.Errorf("fabric: lease ttl/window must satisfy 0 < window < ttl (ttl %s, window %s)", ttl, window)
	}
	return &LeaseRenewer{Clock: clock, Lister: lister, Renew: renew, TTL: ttl, Window: window}, nil
}

// Tick performs one renewal pass at the clock's now.
func (r *LeaseRenewer) Tick(ctx context.Context) (LeaseReport, error) {
	report := LeaseReport{Failed: map[string]error{}}
	items, err := r.Lister.ListLeases(ctx)
	if err != nil {
		return report, err
	}
	now := r.Clock.Now()
	sort.Slice(items, func(i, j int) bool { return items[i].AllocationID < items[j].AllocationID })
	for _, item := range items {
		if !liveStates[item.State] || item.LeaseExpiry.IsZero() {
			continue
		}
		if !item.LeaseExpiry.After(now) {
			report.Expired = append(report.Expired, item.AllocationID)
			continue
		}
		if item.LeaseExpiry.After(now.Add(r.Window)) {
			continue // not due yet
		}
		if err := r.Renew.RenewBundleLease(item.AllocationID, r.TTL); err != nil {
			report.Failed[item.AllocationID] = err
			continue
		}
		report.Renewed = append(report.Renewed, item.AllocationID)
	}
	return report, nil
}

// Run ticks until ctx is done. Tick errors are reported, never fatal:
// a missed renewal surfaces in the next pass or as expiry.
func (r *LeaseRenewer) Run(ctx context.Context, interval time.Duration, report func(LeaseReport, error)) error {
	if interval <= 0 {
		return errors.New("fabric: lease renewer interval must be positive")
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			rep, err := r.Tick(ctx)
			if report != nil {
				report(rep, err)
			}
		}
	}
}
