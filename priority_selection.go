package main

import (
	"context"
	"sort"
)

// Only host-supplied candidates are eligible; never reconstruct missing accounts
// from management metadata, which lacks the host's per-request eligibility checks.
func candidatePriorityTiers(ids []string, priorities map[string]int) [][]string {
	groups := make(map[int][]string)
	for _, id := range ids {
		groups[priorities[id]] = append(groups[priorities[id]], id)
	}
	levels := make([]int, 0, len(groups))
	for level := range groups {
		levels = append(levels, level)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(levels)))
	tiers := make([][]string, 0, len(levels))
	for _, level := range levels {
		tiers = append(tiers, groups[level])
	}
	return tiers
}

func choosePriorityAndReserve(ctx context.Context, authority Authority, tiers [][]string, priorities map[string]int,
	cfg pluginConfig, class requestClass, trace *schedulerTrace) (string, Lease, error) {
	for _, ids := range tiers {
		if trace != nil {
			level := priorities[ids[0]]
			for i := range trace.event.Candidates {
				if trace.event.Candidates[i].HostPriority == level {
					trace.event.Candidates[i].PriorityEligible = true
				}
			}
			if trace.event.Focus != nil && trace.event.Focus.HostPriority == level {
				trace.event.Focus.PriorityEligible = true
			}
		}
		id, lease, err := chooseAndReserveObserved(ctx, authority, ids, cfg, class, trace)
		if err == nil {
			if trace != nil {
				level := priorities[id]
				trace.event.SelectedHostPriority = &level
			}
			return id, lease, nil
		}
		if !isCapacityError(err) {
			return "", Lease{}, err
		}
	}
	return "", Lease{}, capacityAdmissionError()
}
