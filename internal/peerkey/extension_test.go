package peerkey

import (
	"crypto/ed25519"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// muster #638: a header that carries its own signature, outside the request's.

const extURI = "/v1/machines/beta/sessions/s1/input"

var extBody = []byte(`{"text":"hello"}`)

// oldSignedText is the text a peer built before the extension headers computes
// for a request, written out here so a change to Canonical or AssertionHeaders
// cannot change both sides of the comparison at once.
func oldSignedText(r *http.Request, h Header) []byte {
	lines := []string{
		"muster-sig-v1",
		r.Method,
		r.URL.RequestURI(),
		BodyDigest(extBody),
		"beta",
		h.Machine,
		strconv.FormatInt(h.TS, 10),
		h.Nonce,
		r.Header.Get("Fleet-On-Behalf-Of"),
		r.Header.Get("Fleet-Human-Relay"),
		r.Header.Get("Fleet-Remote-Control"),
		r.Header.Get("Fleet-Acting-Person"),
		r.Header.Get("Fleet-Acting-Issuer"),
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

func parsed(t *testing.T, r *http.Request) Header {
	t.Helper()
	h, err := ParseAuthorization(r.Header.Get("Authorization"))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestExtension_AnOlderKeyedPeerStillAcceptsTheRequest(t *testing.T) {
	pub, path := newKey(t)
	s, err := NewSigner(path, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	relay := map[string]string{"Fleet-On-Behalf-Of": "session:alpha/a"}
	with := signed(t, s, http.MethodPost, extURI, extBody, "beta", map[string]string{
		"Fleet-On-Behalf-Of": "session:alpha/a", ReplyRequestHeader: EncodeExtension([]byte("abc")),
	})
	without := signed(t, s, http.MethodPost, extURI, extBody, "beta", relay)
	for name, r := range map[string]*http.Request{"with": with, "without": without} {
		h := parsed(t, r)
		if !ed25519.Verify(pub, oldSignedText(r, h), h.Sig) {
			t.Errorf("%s the header: an older peer's text does not verify", name)
		}
	}
	// A request without the header carries nothing new at all.
	var names []string
	for name := range without.Header {
		names = append(names, name)
	}
	slices.Sort(names)
	want := []string{"Authorization", DigestHeader, "Fleet-On-Behalf-Of"}
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("a request with no reply request carries %v, want %v", names, want)
	}
}

func TestExtension_IsBoundToItsRequest(t *testing.T) {
	pub, path := newKey(t)
	s, err := NewSigner(path, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	otherPub, _ := newKey(t)
	r := signed(t, s, http.MethodPost, extURI, extBody, "beta",
		map[string]string{ReplyRequestHeader: EncodeExtension([]byte("abc"))})
	h := parsed(t, r)
	values, failed := CheckExtensions(h, r, "beta", pub)
	if values[ReplyRequestHeader] != "abc" || len(failed) != 0 {
		t.Fatalf("a genuine header: values %v failed %v", values, failed)
	}
	genuine := r.Header.Get(ReplyRequestHeader)
	_, sig, _ := strings.Cut(genuine, "; ")

	refused := func(name string, h Header, self string, key ed25519.PublicKey, header ...string) {
		t.Helper()
		req := r.Clone(r.Context())
		req.Header.Del(ReplyRequestHeader)
		for _, v := range header {
			req.Header.Add(ReplyRequestHeader, v)
		}
		values, failed := CheckExtensions(h, req, self, key)
		if len(values) != 0 || !slices.Equal(failed, []string{ReplyRequestHeader}) {
			t.Errorf("%s: values %v failed %v, want it dropped", name, values, failed)
		}
	}
	refused("a changed value", h, "beta", pub, EncodeExtension([]byte("abd"))+"; "+sig)
	refused("another target", h, "gamma", pub, genuine)
	for name, change := range map[string]func(*Header){
		"another sender": func(h *Header) { h.Machine = "delta" },
		"another time":   func(h *Header) { h.TS++ },
		"another nonce":  func(h *Header) { h.Nonce += "x" },
	} {
		changed := h
		change(&changed)
		refused(name, changed, "beta", pub, genuine)
	}
	refused("another key", h, "beta", otherPub, genuine)
	refused("no signature", h, "beta", pub, EncodeExtension([]byte("abc")))
	refused("a repeated header", h, "beta", pub, genuine, genuine)
	refused("a malformed value", h, "beta", pub, "v=***")

	// The same value and signature under another extension name do not verify.
	encoded, _, sigBytes, err := splitExtension(genuine)
	if err != nil {
		t.Fatal(err)
	}
	if ed25519.Verify(pub, ExtensionMessage("Fleet-Other", encoded, "beta", h.Machine, h.TS, h.Nonce), sigBytes) {
		t.Error("the signature is not bound to the header's name")
	}

	// Verify accepts a retired key within its grace by trying each key; the
	// extension is checked with whichever one verified the request.
	newPub, newPath := newKey(t)
	now := time.Unix(h.TS, 0)
	i, err := Verify(h, r, extBody, "beta", []ed25519.PublicKey{newPub, pub}, now, NewReplayCache(8))
	if err != nil {
		t.Fatal(err)
	}
	if values, _ := CheckExtensions(h, r, "beta", []ed25519.PublicKey{newPub, pub}[i]); values[ReplyRequestHeader] != "abc" {
		t.Error("a retired key in grace does not check the extension")
	}
	ns, err := NewSigner(newPath, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	r2 := signed(t, ns, http.MethodPost, extURI, extBody, "beta",
		map[string]string{ReplyRequestHeader: EncodeExtension([]byte("abc"))})
	if values, _ := CheckExtensions(parsed(t, r2), r2, "beta", newPub); values[ReplyRequestHeader] != "abc" {
		t.Error("the new key does not check the extension")
	}
}

// muster #612: the two headers a relayed create carries stay outside the
// request's signed text too, so a peer built before them accepts the create.
func TestSigned_AnOlderKeyedPeerAcceptsTheOpenerHeaders(t *testing.T) {
	pub, path := newKey(t)
	s, err := NewSigner(path, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	r := signed(t, s, http.MethodPost, extURI, extBody, "beta", map[string]string{
		"Fleet-On-Behalf-Of": "webui", "Fleet-Acting-Person": "u-1", "Fleet-Acting-Issuer": "idp",
		ActingSessionHeader: EncodeExtension([]byte(`{"machine":"alpha","id":"lead"}`)),
		SenderHeader:        EncodeExtension([]byte(`{"kind":"service","name":"webui","machine":"alpha"}`)),
	})
	h := parsed(t, r)
	if !ed25519.Verify(pub, oldSignedText(r, h), h.Sig) {
		t.Error("an older peer's text does not verify")
	}
	values, failed := CheckExtensions(h, r, "beta", pub)
	if len(failed) != 0 || values[ActingSessionHeader] == "" || values[SenderHeader] == "" {
		t.Errorf("values %v failed %v, want both headers signed", values, failed)
	}
	// One header's value does not pass as the other's.
	moved := r.Clone(r.Context())
	moved.Header.Set(SenderHeader, r.Header.Get(ActingSessionHeader))
	if _, failed := CheckExtensions(h, moved, "beta", pub); !slices.Equal(failed, []string{SenderHeader}) {
		t.Errorf("a value moved between headers: failed %v", failed)
	}
}

// muster #738: the same header on a send, naming a session, leaves the signed
// text as an older peer reads it.
func TestSigned_AnOlderKeyedPeerAcceptsASenderOnAnInput(t *testing.T) {
	pub, path := newKey(t)
	s, err := NewSigner(path, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	r := signed(t, s, http.MethodPost, "/v1/machines/beta/sessions/s1/input", extBody, "beta", map[string]string{
		SenderHeader: EncodeExtension([]byte(`{"kind":"session","name":"planner","session":"s-1","machine":"alpha"}`)),
	})
	h := parsed(t, r)
	if !ed25519.Verify(pub, oldSignedText(r, h), h.Sig) {
		t.Error("an older peer's text does not verify")
	}
	if values, failed := CheckExtensions(h, r, "beta", pub); len(failed) != 0 || values[SenderHeader] == "" {
		t.Errorf("values %v failed %v, want the header signed", values, failed)
	}
}
