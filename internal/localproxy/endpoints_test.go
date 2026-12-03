package localproxy

import (
	"net/netip"
	"testing"
)

func TestEndpointsFollowTunnelOwnership(t *testing.T) {
	var wantDefault Endpoints
	if !InstanceScoped {
		wantDefault = Endpoints{
			Bypass: netip.MustParseAddrPort("127.0.0.1:14985"),
			Tunnel: netip.MustParseAddrPort("127.0.0.1:14986"),
		}
	}
	if got := Current(); got != wantDefault {
		t.Fatalf("before publish: got %+v, want %+v", got, wantDefault)
	}

	endpoints := Endpoints{
		Bypass: netip.MustParseAddrPort("127.0.0.1:31451"),
		Tunnel: netip.MustParseAddrPort("127.0.0.1:31452"),
	}
	releaseFirst := Publish(endpoints)
	t.Cleanup(releaseFirst)
	releaseSecond := Publish(endpoints)
	t.Cleanup(releaseSecond)
	releaseFirst()
	if got := Current(); got != endpoints {
		t.Fatalf("old owner cleared reused addresses: got %+v, want %+v", got, endpoints)
	}
	releaseSecond()
	if got := Current(); got != wantDefault {
		t.Fatalf("after release: got %+v, want %+v", got, wantDefault)
	}
}
