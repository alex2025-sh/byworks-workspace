package giftrequest

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type CheckStatus string

const (
	CheckPass    CheckStatus = "PASS"
	CheckFail    CheckStatus = "FAIL"
	CheckUnknown CheckStatus = "UNKNOWN" // data unavailable: counts as "not confirmed passed"
)

const (
	CheckTier     = "tier_meets_threshold"
	CheckSource   = "source_not_custom"
	CheckNoRepeat = "no_same_type_in_12m"
)

type Check struct {
	Name     string      `json:"name"`
	Status   CheckStatus `json:"status"`
	Evidence string      `json:"evidence"`
}

type EligibilityResult struct {
	Checks      []Check   `json:"checks"`
	AllPassed   bool      `json:"all_passed"`
	EvaluatedAt time.Time `json:"evaluated_at"`
}

// Eligibility evaluates the three direct-dispatch conditions. It is pure
// business logic over platform capabilities and is the single source of truth:
// the agent only explains its output.
type Eligibility struct {
	Profiles VIPProfiles
	History  GiftHistory
	Config   EligibilityConfig
}

func (e Eligibility) Evaluate(ctx context.Context, uid, giftType string, now time.Time) EligibilityResult {
	res := EligibilityResult{EvaluatedAt: now}

	profile, perr := e.Profiles.Get(ctx, uid)

	// 1. VIP Tier meets the threshold configured for the selected gift type.
	tier := Check{Name: CheckTier}
	switch {
	case perr != nil:
		tier.Status, tier.Evidence = CheckUnknown, "VIP profile unavailable: "+perr.Error()
	case giftType == "":
		tier.Status, tier.Evidence = CheckUnknown, "gift type not selected"
	default:
		min, ok, err := e.Config.TierThreshold(ctx, giftType)
		switch {
		case err != nil:
			tier.Status, tier.Evidence = CheckUnknown, "threshold config unavailable: "+err.Error()
		case !ok:
			tier.Status, tier.Evidence = CheckUnknown, fmt.Sprintf("no tier threshold configured for %s", giftType)
		case profile.Tier >= min:
			tier.Status, tier.Evidence = CheckPass, fmt.Sprintf("VIP %d >= VIP %d", profile.Tier, min)
		default:
			tier.Status, tier.Evidence = CheckFail, fmt.Sprintf("VIP %d < VIP %d", profile.Tier, min)
		}
	}

	// 2. VIP Source is not Custom.
	src := Check{Name: CheckSource}
	switch {
	case perr != nil:
		src.Status, src.Evidence = CheckUnknown, "VIP profile unavailable"
	case profile.Source == "":
		src.Status, src.Evidence = CheckUnknown, "VIP source empty"
	case strings.EqualFold(profile.Source, "Custom"):
		src.Status, src.Evidence = CheckFail, "VIP source is Custom"
	default:
		src.Status, src.Evidence = CheckPass, "VIP source is "+profile.Source
	}

	// 3. No gift of the same type in the past 12 months.
	rep := Check{Name: CheckNoRepeat}
	if giftType == "" {
		rep.Status, rep.Evidence = CheckUnknown, "gift type not selected"
	} else if last, found, err := e.lastSameType(ctx, uid, giftType, now.AddDate(-1, 0, 0)); err != nil {
		rep.Status, rep.Evidence = CheckUnknown, "gift history unavailable: "+err.Error()
	} else if found {
		rep.Status, rep.Evidence = CheckFail, fmt.Sprintf("received %s on %s", giftType, last.Format("2006-01-02"))
	} else {
		rep.Status, rep.Evidence = CheckPass, "no "+giftType+" gift in past 12 months"
	}

	res.Checks = []Check{tier, src, rep}
	res.AllPassed = tier.Status == CheckPass && src.Status == CheckPass && rep.Status == CheckPass
	return res
}

func (e Eligibility) lastSameType(ctx context.Context, uid, giftType string, since time.Time) (time.Time, bool, error) {
	recs, err := e.History.List(ctx, uid, since)
	if err != nil {
		return time.Time{}, false, err
	}
	var last time.Time
	found := false
	for _, r := range recs {
		if r.GiftType == giftType && !r.ReceivedAt.Before(since) && r.ReceivedAt.After(last) {
			last, found = r.ReceivedAt, true
		}
	}
	return last, found, nil
}
