package tmux

import (
	"context"
	"errors"
	"sort"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The driver's half of a resume (muster #623): the facts about which sessions a
// usage limit cut off, and the claim that stops one being sent to twice for one
// refusal. The claim lives on the cut-off record itself, because rename,
// recycled ids and pruning already work there.

var _ driver.QuotaResumer = (*Driver)(nil)

// CutOffs implements driver.QuotaResumer.
func (d *Driver) CutOffs() []driver.CutOff {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []driver.CutOff
	for id, c := range d.cutOffs {
		if !c.observed || !c.live() {
			continue
		}
		cut := driver.CutOff{
			ID: id, StartedAt: c.created, Credential: c.credential, Refusal: c.refusal,
			Claimed: !c.claimed.Before(c.refusal),
		}
		if !c.resetsAt.IsZero() {
			at := c.resetsAt
			cut.ResetsAt = &at
		}
		out = append(out, cut)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Refusal.Equal(out[j].Refusal) {
			return out[i].Refusal.Before(out[j].Refusal)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// QuotaBlocks implements driver.QuotaResumer.
func (d *Driver) QuotaBlocks() []fleet.QuotaBlock { return d.quotaBlocks() }

var (
	errClaimGone    = errors.New("the session's cut-off is no longer there to claim")
	errClaimed      = errors.New("this refusal has already been resumed once")
	errClaimNoStore = errors.New("this machine keeps no state directory, so a claim would not survive a restart")
)

// ClaimResume implements driver.QuotaResumer.
func (d *Driver) ClaimResume(id string, startedAt, refusal time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.cutOffs[id]
	if c == nil || !c.observed || !c.live() || !c.created.Equal(startedAt) || !c.refusal.Equal(refusal) {
		return errClaimGone
	}
	if !c.claimed.Before(refusal) {
		return errClaimed
	}
	if d.store == nil {
		return errClaimNoStore
	}
	before := c.claimed
	c.claimed = refusal
	if err := d.saveQuotaLocked(); err != nil {
		c.claimed = before
		return err
	}
	return nil
}

// ReleaseResume implements driver.QuotaResumer.
func (d *Driver) ReleaseResume(id string, startedAt, refusal time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.cutOffs[id]
	if c == nil || !c.created.Equal(startedAt) || !c.claimed.Equal(refusal) {
		return
	}
	c.claimed = time.Time{}
	_ = d.saveQuotaLocked()
}

// ResumeVerdict implements driver.QuotaResumer.
func (d *Driver) ResumeVerdict(ctx context.Context, id string, since time.Time) (driver.ResumeVerdict, error) {
	listCtx, cancel := d.bounded(ctx)
	defer cancel()
	rows, err := d.enumerateRows(listCtx, driver.PassReasonOf(ctx, driver.PassResume))
	if err != nil {
		return driver.ResumePending, err
	}
	for _, r := range rows {
		if r.session != id {
			continue
		}
		path, ok := d.quotaRecordPathFor(listCtx, r)
		if !ok {
			return driver.ResumePending, nil
		}
		f, v := latestServedEntry(path)
		switch {
		case !f.at.After(since):
		case v == recordCleanTurn:
			return driver.ResumeServed, nil
		case v == recordAPIError && f.category == "rate_limit":
			return driver.ResumeRefused, nil
		}
		return driver.ResumePending, nil
	}
	return driver.ResumePending, nil
}
