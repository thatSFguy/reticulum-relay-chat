package service

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/thatSFguy/reticulum-go/lxmf"
	"github.com/thatSFguy/reticulum-go/rns"
	"github.com/thatSFguy/reticulum-relay-chat/internal/config"
)

// captureIface is an rns.Interface that keeps every frame the transport
// broadcasts, with the moment it went out.
//
// Announces are asserted here as WIRE BYTES rather than as log lines,
// because the log is what said "announced" twice while both packets
// left on the same tick from the same identity. What a destination
// announces is a fact about the packet.
type captureIface struct {
	mu     sync.Mutex
	start  time.Time
	frames []capturedFrame
	inbox  chan []byte
	done   chan struct{}
}

type capturedFrame struct {
	at  time.Duration
	raw []byte
}

func newCaptureIface() *captureIface {
	return &captureIface{
		start: time.Now(),
		inbox: make(chan []byte),
		done:  make(chan struct{}),
	}
}

func (c *captureIface) Send(packet []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frames = append(c.frames, capturedFrame{at: time.Since(c.start), raw: bytes.Clone(packet)})
	return nil
}

func (c *captureIface) Inbox() <-chan []byte  { return c.inbox }
func (c *captureIface) Done() <-chan struct{} { return c.done }

// announcesFor returns the times at which destHash was announced.
func (c *captureIface) announcesFor(t *testing.T, destHash []byte) []time.Duration {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []time.Duration
	for _, f := range c.frames {
		pkt, err := rns.ParsePacket(f.raw)
		if err != nil {
			t.Fatalf("broadcast a frame that does not parse: %v", err)
		}
		if bytes.Equal(pkt.DestHash, destHash) {
			out = append(out, f.at)
		}
	}
	return out
}

// announcedKeyFor returns the public key inside the announce for
// destHash — SPEC §4.2, the body opens with the 64-byte key.
func (c *captureIface) announcedKeyFor(t *testing.T, destHash []byte) []byte {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range c.frames {
		pkt, err := rns.ParsePacket(f.raw)
		if err != nil {
			t.Fatalf("broadcast a frame that does not parse: %v", err)
		}
		if !bytes.Equal(pkt.DestHash, destHash) {
			continue
		}
		if len(pkt.Data) < 64 {
			t.Fatalf("announce body for %x is %d bytes, too short to carry a key", destHash, len(pkt.Data))
		}
		return pkt.Data[:64]
	}
	t.Fatalf("%x was never announced", destHash)
	return nil
}

// announcedAppDataFor returns the app_data inside the announce for
// destHash. Parsed through rns.ParseAnnounce rather than indexed by
// hand: app_data sits after an optional 32-byte ratchet, and a fixed
// offset is the exact mistake SPEC §4.5 warns about.
func (c *captureIface) announcedAppDataFor(t *testing.T, destHash []byte) []byte {
	t.Helper()
	return c.announceFor(t, destHash).AppData
}

// announceFor returns the parsed announce for destHash with its SPEC
// §4.7 stamp checked, which is what strips the 18-byte stamp trailer off
// AppData and records the link cost it declares. A receiver does the
// same before it reads app_data, so asserting on the raw bytes would
// test something no peer ever sees.
func (c *captureIface) announceFor(t *testing.T, destHash []byte) *rns.Announce {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range c.frames {
		pkt, err := rns.ParsePacket(f.raw)
		if err != nil {
			t.Fatalf("broadcast a frame that does not parse: %v", err)
		}
		if !bytes.Equal(pkt.DestHash, destHash) {
			continue
		}
		a, err := rns.ParseAnnounce(pkt)
		if err != nil {
			t.Fatalf("announce for %x does not parse: %v", destHash, err)
		}
		if st := a.CheckStamp(testAnnounceStampValue); st != rns.AnnounceStampValid {
			t.Fatalf("announce for %x carries no valid §4.7 stamp (status %v)", destHash, st)
		}
		return a
	}
	t.Fatalf("%x was never announced", destHash)
	return nil
}

// The rrc.hub announce must carry the SPEC §4.6 CBOR map.
//
// It used to carry the hub name as bare UTF-8, and the failure that
// caused is silent in both directions: a CBOR decoder reading a bare
// name consumes its first letter as an item header and returns a
// plausible-looking truncation ("Michmesh RRC Hub" -> "ichmesh RRC H"),
// while the sending hub logs a clean "announced rrc.hub". Nothing short
// of decoding the bytes off the wire catches it, which is why this is
// asserted here and not against cfg.Hub.Name somewhere upstream.
func TestTheHubAnnounceCarriesTheCborAppDataMap(t *testing.T) {
	h := notifyingConfig(t.TempDir())
	// A name whose first byte is a valid CBOR byte-string head, so a
	// regression to the bare form would decode without erroring rather
	// than failing loudly.
	h.Name = "Michmesh RRC Hub"
	svc := newTestService(t, h)
	cap := newCaptureIface()
	svc.transport.AddInterface(cap)

	svc.announceOnce()

	appData := cap.announcedAppDataFor(t, svc.destHash)

	// Decoded whole: leftover bytes are what made the bare form look
	// like a valid decode in the first place.
	var got map[string]any
	if err := cbor.Unmarshal(appData, &got); err != nil {
		t.Fatalf("rrc.hub app_data is not a CBOR map: %v (bytes %x)", err, appData)
	}
	if got["hub"] != h.Name {
		t.Errorf("app_data hub = %q, want %q", got["hub"], h.Name)
	}
	if got["proto"] != "rrc" {
		t.Errorf("app_data proto = %v, want \"rrc\"", got["proto"])
	}
	if v, ok := got["v"].(uint64); !ok || v != 1 {
		t.Errorf("app_data v = %v (%T), want 1", got["v"], got["v"])
	}
}

// Each announce must declare the SPEC §6.1.1 link cost its destination
// enforces. The two are set in different places — the §4.7 trailer by
// the announce builder, the requirement by RegisterLocal — and a client
// grinds what the announce says. If they drift, every link request
// misses and is refused with no LRPROOF, which the client sees only as
// an establishment timeout.
func TestEachAnnounceDeclaresTheLinkCostItsDestinationEnforces(t *testing.T) {
	svc := newTestService(t, notifyingConfig(t.TempDir()))
	cap := newCaptureIface()
	svc.transport.AddInterface(cap)

	svc.announceOnce()
	svc.announceDelivery()

	for _, tc := range []struct {
		name string
		dest []byte
		want float64
	}{
		{"rrc.hub", svc.destHash, hubLinkCost},
		{"lxmf.delivery", svc.lxmfDest, lxmf.DeliveryLinkCost},
	} {
		a := cap.announceFor(t, tc.dest)
		if a.LinkCost == nil {
			t.Errorf("%s announce declares no link cost", tc.name)
			continue
		}
		if *a.LinkCost != tc.want {
			t.Errorf("%s announces link cost %g, want %g", tc.name, *a.LinkCost, tc.want)
		}
	}
}

// The two destinations must announce DIFFERENT public keys.
//
// This is the assertion the identity split actually rests on, and the
// one the tests around Service.lxmfDest do not make: that field is
// derived in New, while the announce is built somewhere else entirely.
// Point either builder back at s.identity and every other test still
// passes while the hub announces both destinations under one key again
// — which is the whole condition a client could collapse into a single
// entry (see Config.LXMFIdentityPath).
func TestTheTwoAnnouncesCarryDifferentIdentities(t *testing.T) {
	svc := newTestService(t, notifyingConfig(t.TempDir()))
	cap := newCaptureIface()
	svc.transport.AddInterface(cap)

	svc.announceOnce()
	svc.announceDelivery()

	hubKey := cap.announcedKeyFor(t, svc.destHash)
	lxmfKey := cap.announcedKeyFor(t, svc.lxmfDest)

	if !bytes.Equal(hubKey, svc.identity.PublicKey()) {
		t.Error("rrc.hub was not announced under the hub identity")
	}
	if !bytes.Equal(lxmfKey, svc.lxmfIdentity.PublicKey()) {
		t.Error("lxmf.delivery was not announced under the notification identity")
	}
	if bytes.Equal(hubKey, lxmfKey) {
		t.Error("both destinations announced the same public key — the split exists to prevent exactly this")
	}
}

// The two announces must never leave on the same tick.
//
// They used to: announceLoop called announceOnce and announceDelivery
// back to back, putting two packets on one interface in the same
// millisecond. A receiving stack reads that as a burst rather than as
// two independent destinations, and RNS announce rate control is per
// interface — so a burst is the shape most likely to be queued or
// dropped, invisibly, since SPEC §4.5 announces are unacknowledged.
//
// Asserted as a minimum SEPARATION rather than as exact timestamps: the
// contract is that the two never coincide, and a scheduler under -race
// is not a stopwatch.
func TestTheDeliveryAnnounceNeverSharesATickWithTheHub(t *testing.T) {
	const iv = 300 * time.Millisecond

	h := notifyingConfig(t.TempDir())
	h.AnnounceInterval = config.Duration{Duration: iv}
	svc := newTestService(t, h)
	cap := newCaptureIface()
	svc.transport.AddInterface(cap)

	// Three hub ticks (300/600/900ms) and the delivery announces that
	// fall between them (150/450/750ms).
	ctx, cancel := context.WithTimeout(context.Background(), iv*35/10)
	defer cancel()
	go svc.announceLoop(ctx)
	<-ctx.Done()

	hubAt := cap.announcesFor(t, svc.destHash)
	lxmfAt := cap.announcesFor(t, svc.lxmfDest)
	if len(hubAt) < 2 || len(lxmfAt) < 2 {
		t.Fatalf("expected repeated announces of both destinations, got %d rrc.hub and %d lxmf.delivery in %v",
			len(hubAt), len(lxmfAt), iv*35/10)
	}

	// The delivery destination leads: its loop waits iv/2, so its first
	// announce lands before the hub's first full tick. This is what
	// makes the offset an offset rather than a coincidence.
	if lxmfAt[0] >= hubAt[0] {
		t.Errorf("first lxmf.delivery announce at %v did not lead the first rrc.hub announce at %v",
			lxmfAt[0], hubAt[0])
	}

	// And no pair of them coincides.
	const minGap = iv / 4
	for _, l := range lxmfAt {
		for _, hh := range hubAt {
			if gap := l - hh; gap < minGap && gap > -minGap {
				t.Errorf("announces %v apart (rrc.hub at %v, lxmf.delivery at %v); want at least %v",
					gap, hh, l, minGap)
			}
		}
	}
}
