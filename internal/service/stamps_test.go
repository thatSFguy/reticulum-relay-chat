package service

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/thatSFguy/reticulum-go/lxmf"
	"github.com/thatSFguy/reticulum-go/rns"
)

// linkRequestAt returns a packed LINKREQUEST to destHash whose X25519 key
// meets `at` but NOT `miss` (SPEC §6.1.1), and its link_id. miss <= at
// asks only for a request that meets at.
func linkRequestAt(t *testing.T, destHash []byte, at, miss float64) (raw, linkID []byte) {
	t.Helper()
	for i := 0; i < 1000; i++ {
		link, pkt, err := rns.NewLinkManager().StartLinkAsInitiatorStamped(context.Background(), destHash, nil, at)
		if err != nil {
			t.Fatalf("StartLinkAsInitiatorStamped: %v", err)
		}
		r, err := rns.ParseLinkRequest(pkt)
		if err != nil {
			t.Fatalf("ParseLinkRequest: %v", err)
		}
		if miss > at && rns.LinkRequestStampValid(r, destHash, miss) {
			continue
		}
		raw, err := pkt.Pack()
		if err != nil {
			t.Fatalf("Pack: %v", err)
		}
		return raw, link.ID
	}
	t.Fatalf("could not draw a LINKREQUEST at %g that misses %g", at, miss)
	return nil, nil
}

// answered reports whether the hub has sent an LRPROOF for linkID
// (SPEC §6.2: the proof is addressed to the link_id).
func (c *captureIface) answered(t *testing.T, linkID []byte) bool {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range c.frames {
		p, err := rns.ParsePacket(f.raw)
		if err == nil && p.PacketType == rns.PacketProof && p.Context == rns.ContextLRProof &&
			bytes.Equal(p.DestHash, linkID) {
			return true
		}
	}
	return false
}

func (c *captureIface) waitAnswered(t *testing.T, what string, linkID []byte) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if c.answered(t, linkID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s: no LRPROOF for a correctly stamped LINKREQUEST", what)
}

// The rrc.hub destination must ENFORCE the link cost it announces, on
// the wire, not merely declare it. TestEachAnnounceDeclaresTheLinkCostItsDestinationEnforces
// checks the announce; this checks RegisterLocal. Under TestMain the
// library's default cost is 4, so a request stamped at 4 but short of
// hubLinkCost is exactly what a hub that forgot LocalDestination.LinkCost
// would answer — and a client that ground what the announce said would
// then be fine while one that ground less would get in, which is the
// drift the shared constant exists to prevent.
//
// The lxmf.delivery destination asks LESS than the test default (3.25 <
// 4), so a request at 3.25 that misses 4 is answered only if
// lxmf.NewDelivery's cost really is what we announce for it.
//
// Requests are dispatched in order, so once the good request's LRPROOF
// is out, the one sent ahead of it has certainly been handled.
func TestTheHubEnforcesTheLinkCostItAnnounces(t *testing.T) {
	svc := newTestService(t, notifyingConfig(t.TempDir()))
	cap := newCaptureIface()
	svc.transport.AddInterface(cap)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.transport.Run(ctx)

	cheap, cheapID := linkRequestAt(t, svc.destHash, 4, hubLinkCost)
	good, goodID := linkRequestAt(t, svc.destHash, hubLinkCost, 0)
	cap.inbox <- cheap
	cap.inbox <- good
	cap.waitAnswered(t, "rrc.hub", goodID)
	if cap.answered(t, cheapID) {
		t.Fatalf("rrc.hub answered a LINKREQUEST that misses its %g link cost", hubLinkCost)
	}

	lx, lxID := linkRequestAt(t, svc.lxmfDest, lxmf.DeliveryLinkCost, 4)
	cap.inbox <- lx
	cap.waitAnswered(t, "lxmf.delivery", lxID)
}

// The stamps New grinds must land in StampDir, for BOTH destinations.
// The store is process-wide and must be installed before
// newLXMFNotifier, whose lxmf.NewDelivery starts the lxmf.delivery
// grind — installed after, that stamp lives in memory only and every
// restart re-grinds it before the hub can send a notification.
func TestDestinationStampsArePersistedBesideTheIdentity(t *testing.T) {
	h := notifyingConfig(t.TempDir())
	svc := newTestService(t, h) // waits for the grinds, writes included

	for _, tc := range []struct {
		name string
		dest []byte
	}{
		{"rrc.hub", svc.destHash},
		{"lxmf.delivery", svc.lxmfDest},
	} {
		p := filepath.Join(h.StampDir(), hex.EncodeToString(tc.dest)+".dstamp")
		b, err := os.ReadFile(p)
		if err != nil {
			t.Errorf("%s stamp not persisted: %v", tc.name, err)
			continue
		}
		if len(b) != rns.AnnounceStampLen {
			t.Errorf("%s stamp is %d bytes, want %d", tc.name, len(b), rns.AnnounceStampLen)
		}
	}
}
