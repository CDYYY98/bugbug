package main

import (
	"sort"
	"time"
)

type allocationClaimant struct {
	OrgID          string
	Weight         int
	EarliestExpiry time.Time
}

// hamiltonShares apportions supply across claimants by remaining-need weight.
// Leftover seats go to the largest remainder; ties prefer the earlier
// reservation expiry, then the original claimant index.
func hamiltonShares(supply int, claimants []allocationClaimant) []int {
	shares := make([]int, len(claimants))
	if supply < 1 || len(claimants) == 0 {
		return shares
	}
	var total int64
	for _, claimant := range claimants {
		if claimant.Weight > 0 {
			total += int64(claimant.Weight)
		}
	}
	if total == 0 {
		return shares
	}
	supply64 := int64(supply)
	if supply64 > total {
		supply64 = total
	}
	type remainder struct {
		index  int
		numer  int64
		expiry time.Time
	}
	remainders := make([]remainder, 0, len(claimants))
	var assigned int64
	for index, claimant := range claimants {
		if claimant.Weight < 1 {
			continue
		}
		product := supply64 * int64(claimant.Weight)
		share := int(product / total)
		if share > claimant.Weight {
			share = claimant.Weight
		}
		shares[index] = share
		assigned += int64(share)
		remainders = append(remainders, remainder{
			index:  index,
			numer:  product % total,
			expiry: claimant.EarliestExpiry,
		})
	}
	leftover := int(supply64 - assigned)
	sort.SliceStable(remainders, func(i, j int) bool {
		if remainders[i].numer != remainders[j].numer {
			return remainders[i].numer > remainders[j].numer
		}
		if !remainders[i].expiry.Equal(remainders[j].expiry) {
			if remainders[i].expiry.IsZero() {
				return false
			}
			if remainders[j].expiry.IsZero() {
				return true
			}
			return remainders[i].expiry.Before(remainders[j].expiry)
		}
		return remainders[i].index < remainders[j].index
	})
	for _, item := range remainders {
		if leftover < 1 {
			break
		}
		if shares[item.index] >= claimants[item.index].Weight {
			continue
		}
		shares[item.index]++
		leftover--
	}
	return shares
}

func allocationSelectOrgIDs(claimants []allocationClaimant, limit int) []string {
	if limit < 1 || len(claimants) == 0 {
		return nil
	}
	ordered := append([]allocationClaimant(nil), claimants...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Weight != ordered[j].Weight {
			return ordered[i].Weight > ordered[j].Weight
		}
		if !ordered[i].EarliestExpiry.Equal(ordered[j].EarliestExpiry) {
			if ordered[i].EarliestExpiry.IsZero() {
				return false
			}
			if ordered[j].EarliestExpiry.IsZero() {
				return true
			}
			return ordered[i].EarliestExpiry.Before(ordered[j].EarliestExpiry)
		}
		return ordered[i].OrgID < ordered[j].OrgID
	})
	if len(ordered) > limit {
		ordered = ordered[:limit]
	}
	orgIDs := make([]string, 0, len(ordered))
	for _, claimant := range ordered {
		if claimant.Weight > 0 {
			orgIDs = append(orgIDs, claimant.OrgID)
		}
	}
	return orgIDs
}
