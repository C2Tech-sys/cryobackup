package ui

import (
	"context"
	"strings"

	"github.com/c2tech-sys/cryobackup/internal/console/auth"
	"github.com/c2tech-sys/cryobackup/internal/console/restores"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/logx"
)

// PL-D (g): a zip download (ADR 0030, ADR 0008) leaves no run: the zip streams from the repository
// through the maintenance worker, and the device's agent is not involved, so the History tab, which
// lists runs, never showed it, while a restore to the device (the agent reports it as a run) did.
// The record of a download is its restore request (store.RestoreRequest, mode download_zip), written
// when the operator created it and updated when it was fetched. The History tab lists the newest of
// them under the runs. No schema change: the rows exist already.

// historyDownloadsMax is how many downloads the History tab lists; the restore request rows older
// than that are still on their own pages.
const historyDownloadsMax = 20

// DownloadRow is one zip download of the History tab.
type DownloadRow struct {
	ID      string
	Started string
	ISO     string
	Chip    Chip
	// Items is "3 items"; Text the outcome sentence (restores.DescribeOutcome); Count how often the zip
	// was fetched ("" when never); By the account that created it.
	Items string
	Text  string
	Count string
	By    string
	Href  string
}

// downloadChip is the chip of a download's status.
func downloadChip(id, status, errClass string) Chip {
	ch := Chip{ID: "dl-" + id, Label: strings.ToUpper(status), Class: ClassNeutral, Small: true}
	switch status {
	case "delivered":
		ch.Label, ch.Class = "DOWNLOADED", ClassOK
		if errClass != "" { // the last fetch was cut off
			ch.Class = ClassWarn
		}
	case "ready":
		ch.Label, ch.Class = "READY", ClassInfo
	case "queued", "running":
		ch.Class = ClassInfo
	case "failed":
		ch.Class = ClassCrit
	}
	return ch
}

// downloadRows reads the device's zip downloads, newest first. ok is false when the read failed,
// which the tab says (an unreadable list is not an empty one); more says there are older ones.
func (s *Service) downloadRows(ctx context.Context, p *auth.Principal, deviceID string, c fmtCtx) (rows []DownloadRow, more, ok bool) {
	l, err := s.Store.ListRestoreRequests(ctx, p.Scope, deviceID, store.Page{Limit: 100})
	if err != nil {
		s.log().Error("ui: downloads unreadable for the history tab", logx.Err(err))
		return nil, false, false
	}
	for _, rr := range l.Items {
		if rr.Mode != store.RestoreModeDownloadZip {
			continue
		}
		if len(rows) == historyDownloadsMax {
			more = true
			break
		}
		row := DownloadRow{ID: rr.ID, Started: c.dayClock(rr.CreatedAt), ISO: rr.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
			Chip: downloadChip(rr.ID, rr.Status, rr.ErrorClass), Items: plural(rr.SelectionCount, "item", "items"),
			Text: restores.DescribeOutcome(rr).Text, By: s.accountName(ctx, rr.RequestedBy), Href: "/restores/" + rr.ID}
		if rr.DownloadCount > 0 {
			row.Count = plural(rr.DownloadCount, "download", "downloads")
		}
		rows = append(rows, row)
	}
	return rows, more || l.NextCursor != "", true
}
