package sync

import (
	"reflect"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

func TestHandlerForDispatch(t *testing.T) {
	vol := &config.Volume{Name: "pics", Path: "/tmp/pics"}
	for name, tc := range map[string]struct {
		pair Pair
		want Handler
	}{
		"local mirror": {Pair{Volume: vol, Destination: &config.Destination{Name: "usb", Type: "local", Root: "/tmp/dst", Format: config.FormatMirror}}, &mirrorHandler{}},
		"sftp mirror":  {Pair{Volume: vol, Destination: &config.Destination{Name: "box", Type: "sftp", Root: "/data", Format: config.FormatMirror}}, &mirrorHandler{}},
		"packed":       {Pair{Volume: vol, Destination: &config.Destination{Name: "box", Type: "sftp", Root: "/data", Format: config.FormatEncrypted}}, &packedHandler{}},
		"node":         {Pair{Volume: vol, Node: &config.Node{Name: "nas"}}, &peerHandler{}},
	} {
		h, err := HandlerFor(nil, nil, tc.pair)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if reflect.TypeOf(h) != reflect.TypeOf(tc.want) || h.TargetName() != tc.pair.TargetName() {
			t.Errorf("%s resolved to %T (%q), want %T %q", name, h, h.TargetName(), tc.want, tc.pair.TargetName())
		}
	}

	if _, err := HandlerFor(nil, nil, Pair{Volume: vol}); err == nil {
		t.Errorf("expected error for pair without a target")
	}
	kopia := Pair{Volume: vol, Destination: &config.Destination{Name: "repo", Type: "kopia", Root: "/repo"}}
	if _, err := HandlerFor(nil, nil, kopia); err == nil {
		t.Errorf("expected error for a kopia pair without its wrapper")
	}
}

func TestPeerVerification(t *testing.T) {
	rep := &Report{Status: store.RunStatusSuccess}
	rep.NodeVerify.Matched = []string{"a", "b"}
	v := peerVerification(rep)
	if !v.Verified() || v.Method != VerifyMethodPeer || v.Files != 2 {
		t.Fatalf("verified=%t method=%q files=%d, want true %q 2", v.Verified(), v.Method, v.Files, VerifyMethodPeer)
	}
	rep.Status = store.RunStatusPartial
	if peerVerification(rep).Verified() {
		t.Fatalf("partial peer session must report unverified")
	}
}
