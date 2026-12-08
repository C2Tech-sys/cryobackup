package ui

import (
	"context"
	"strings"

	"github.com/c2tech-sys/cryobackup/internal/console/auth"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/logx"
)

// PL-D (f): the same machine enrolled twice is two devices with one host name, and the board, the
// retired list and the restore wizard all showed "CRYOLAB-A" twice with nothing to tell them apart
// (the operator opened the wrong one in the lab). A device that shares its host name with another
// device of the same customer, retired ones included, gets a short hint next to the name: when it
// was enrolled and the last six characters of its id. A name that is not shared gets none, so the
// common case is unchanged. The comparison is case-insensitive (Windows host names are).

// hintSet maps a device id to its hint. A nil set has none.
type hintSet map[string]string

// of returns the hint of a device, "" when its name is not shared.
func (h hintSet) of(id string) string { return h[id] }

// markFold sets the hint of each row of a retired list.
func (h hintSet) markFold(f *RetiredFold) *RetiredFold {
	if f == nil {
		return nil
	}
	for i := range f.Rows {
		f.Rows[i].NameHint = h[f.Rows[i].ID]
	}
	return f
}

// sameNameHints reads every device the caller may see (retired included) and returns the hints.
// A read that fails gives no hints: the lists still render, without the extra text.
func (s *Service) sameNameHints(ctx context.Context, p *auth.Principal, c fmtCtx) hintSet {
	rows, err := s.Store.ListDeviceRows(ctx, p.Scope, store.DeviceFilter{IncludeRetired: true})
	if err != nil {
		s.log().Error("ui: device names unreadable for the same-name hint", logx.Err(err))
		return nil
	}
	return sameNameHintsOf(rows, c)
}

func sameNameHintsOf(rows []store.DeviceRow, c fmtCtx) hintSet {
	count := map[string]int{}
	key := func(d store.DeviceRow) string { return d.CustomerID + "\x00" + strings.ToLower(d.Hostname) }
	for _, d := range rows {
		count[key(d)]++
	}
	var out hintSet
	for _, d := range rows {
		if count[key(d)] < 2 {
			continue
		}
		if out == nil {
			out = hintSet{}
		}
		out[d.ID] = deviceHint(d.Device, c)
	}
	return out
}

// deviceHint is "enrolled 3 Dec · …a1b2c3".
func deviceHint(d store.Device, c fmtCtx) string {
	tail := d.ID
	if len(tail) > 6 {
		tail = tail[len(tail)-6:]
	}
	h := "…" + tail
	if !d.EnrolledAt.IsZero() {
		h = "enrolled " + c.day(d.EnrolledAt) + " · " + h
	}
	return h
}

// deviceHintOf is the hint of one device, "" when its name is not shared with another device of
// its customer (the device page and the wizards, which know one device).
func (s *Service) deviceHintOf(ctx context.Context, p *auth.Principal, dev store.Device, c fmtCtx) string {
	rows, err := s.Store.ListDeviceRows(ctx, p.Scope, store.DeviceFilter{CustomerID: dev.CustomerID, IncludeRetired: true})
	if err != nil {
		s.log().Error("ui: device names unreadable for the same-name hint", logx.Err(err))
		return ""
	}
	return sameNameHintsOf(rows, c).of(dev.ID)
}
