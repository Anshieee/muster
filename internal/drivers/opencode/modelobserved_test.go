package opencode

// muster #611: modelObserved on a listing comes from what the driver already
// remembers of the session's answers, and only from an answer of this run.

import (
	"context"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

func answeredBy(id, provider, model string, at int64) wireMessage {
	m := asstMsg(id, at, at, step(tok(10, 1, nil, 0, 0), nil))
	m.Info.ProviderID, m.Info.ModelID = provider, model
	return m
}

func listedModels(t *testing.T, d *Driver) (model, observed string) {
	t.Helper()
	col, err := d.List(context.Background(), fleet.RequestFrom(fleet.Caller{}), driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	s := col.Items()[0]
	return s.Model, s.ModelObserved
}

func TestList_ObservedModelCostsNoRequest(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	sess, err := d.Create(context.Background(), testReq, "k1", fleet.SessionSpec{Cwd: "/work/x", Name: "t", Model: "anthropic/asked"})
	if err != nil {
		t.Fatal(err)
	}
	ref := fleet.SessionRef{ID: sess.ID}
	f.setLastMessage(ref.ID, answeredBy("a1", "anthropic", "ran", time.Now().Add(time.Second).UnixMilli()))

	if model, observed := listedModels(t, d); model != "" || observed != "" {
		t.Errorf("before any read: model %q observed %q, want neither: the request is never an observation", model, observed)
	}
	readUsage(t, d, ref.ID)
	reads := messageReadsWith(f, "")
	if model, observed := listedModels(t, d); model != "" || observed != "anthropic/ran" {
		t.Errorf("model %q observed %q, want nothing and anthropic/ran", model, observed)
	}
	if now := messageReadsWith(f, ""); now != reads {
		t.Errorf("the listing made %d message requests", now-reads)
	}
}

// A resumed conversation already holds an earlier session's answers, and an
// answer with no time cannot be placed in either.
func TestList_ObservedModelNeedsAnAnswerOfThisRun(t *testing.T) {
	cases := map[string]int64{"answered before this session started": 1010, "answer with no time": 0}
	for name, at := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeServer(t)
			d := newTestDriver(t, f)
			ref := createOne(t, d, "/work/x", "k1")
			f.setLastMessage(ref.ID, answeredBy("a1", "anthropic", "earlier", at))
			readUsage(t, d, ref.ID)
			if _, observed := listedModels(t, d); observed != "" {
				t.Errorf("observed %q", observed)
			}
		})
	}
}
