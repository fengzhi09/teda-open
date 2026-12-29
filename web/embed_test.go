package web

import "testing"

func TestProtocolMeta(t *testing.T) {
	apiVer, uiRev := ProtocolMeta()
	if apiVer != "1" || uiRev != "2" {
		t.Fatalf("ProtocolMeta() = (%q, %q), want (\"1\", \"2\")", apiVer, uiRev)
	}
}

func TestDistFSConsistency(t *testing.T) {
	fsys, ok := DistFS()
	if ok != Embedded() {
		t.Fatalf("DistFS() ok=%v 与 Embedded()=%v 不一致", ok, Embedded())
	}
	if ok && fsys == nil {
		t.Fatal("DistFS() 返回 ok=true 但 fs 为 nil")
	}
	if !ok && fsys != nil {
		t.Fatal("DistFS() 返回 ok=false 但 fs 非 nil")
	}
}
