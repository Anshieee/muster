package remote

import (
	"context"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #638: a reply crosses on the reply route, and the number never does.
func TestSend_AReplyUsesTheReplyRoute(t *testing.T) {
	var rec capture
	srv := peerServing(t, 200, fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, &rec)
	d := New("peerbox", srv.URL)
	from := &fleet.MessageFrom{Session: "s-1", Machine: "entrybox"}
	if _, err := d.Send(context.Background(), caller, fleet.SessionRef{ID: "s1"}, "pong",
		driver.SendOptions{Submit: true, From: from, ReplyTo: "0123456789abcdef", ReplyNumber: 7}); err != nil {
		t.Fatal(err)
	}
	if rec.path != "/v1/machines/peerbox/requests/0123456789abcdef/input" {
		t.Fatalf("path = %q", rec.path)
	}
	if !strings.Contains(rec.body, `"text":"pong"`) || !strings.Contains(rec.body, `"s-1"`) ||
		strings.Contains(rec.body, "7") || strings.Contains(rec.body, "submit") {
		t.Fatalf("body = %q, want the text and its sender only", rec.body)
	}

	// An ordinary send keeps its route, and asks for a number with a header.
	if _, err := d.Send(context.Background(), caller, fleet.SessionRef{ID: "s1"}, "ping",
		driver.SendOptions{Submit: true, From: from, ReplyRequest: "0123456789abcdef"}); err != nil {
		t.Fatal(err)
	}
	if rec.path != "/v1/machines/peerbox/sessions/s1/input" || strings.Contains(rec.body, "0123456789abcdef") {
		t.Fatalf("path = %q body = %q", rec.path, rec.body)
	}
}
