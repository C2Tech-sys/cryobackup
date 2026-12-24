package ui

// ADR 0041 decision 4: the policy editor's update window over a default policy that sets one.

import (
	"context"
	"errors"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/policy"
)

// uwPath is the catalogue path of the update window.
const uwPath = "schedule.update_window"

// The store composes default ⊕ policy ⊕ override. A template or customer policy is
// sparse: a null there is stripped on save and means "follow the default", so it can
// change the default's update window but not remove it. A device override is a merge
// patch, where a null removes the key, so a device can be set to any time. The editor
// says so rather than offering an Any time that the device would never get.

// uwFloorText is the reason Any time is not offered on a sparse policy.
func uwFloorText(words string) string {
	return "The default policy sets " + words + ". A template or customer policy can change that window but not remove it. Set Any time on the default policy, or on one device with an override."
}

func updateWindowText(w *policy.UpdateWindow) string {
	return "Daily from " + w.Start + " to " + w.End + " (device local time)"
}

// updateWindowFloor marks the update window control of a sparse policy's editor when the
// default policy sets a window (PolUpdateWindow.Floor).
func (s *Service) updateWindowFloor(ctx context.Context, secs []PolSectionView, rec store.PolicyRecord) {
	if rec.Scope == "default" {
		return
	}
	_, def, _, err := s.policyBase(ctx, rec)
	if err != nil && !errors.Is(err, errPolicyBroken) {
		return
	}
	if def.Schedule.UpdateWindow == nil {
		return
	}
	for i := range secs {
		for _, list := range [][]PolFieldView{secs[i].Fields, secs[i].Adv} {
			for j := range list {
				if list[j].UW != nil {
					list[j].UW.Floor = uwFloorText(updateWindowText(def.Schedule.UpdateWindow))
				}
			}
		}
	}
}

// updateWindowFloorErr refuses Any time on a sparse policy over a default window: saved,
// it would be stripped and the devices would keep the default's window.
func updateWindowFloorErr(rec store.PolicyRecord, def, pol policy.Policy) string {
	if rec.Scope == "default" || def.Schedule.UpdateWindow == nil || pol.Schedule.UpdateWindow != nil {
		return ""
	}
	return "Choose Daily: " + uwFloorText(updateWindowText(def.Schedule.UpdateWindow))
}
