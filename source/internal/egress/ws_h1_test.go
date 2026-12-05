package egress

import "testing"

// Non-TOB #1: Clearnet RPC endpoints must keep an HTTP/1.1-only transport for WebSocket
// upgrades so HTTP/2 ALPN cannot break RFC 6455 101 Switching Protocols.
func TestRPCEndpointWebSocketTransportDisablesHTTP2(t *testing.T) {
	ep, err := NewRPCEndpoint(RPCEndpointConfig{
		RawURL:  "https://1.1.1.1/rpc",
		Journal: &recordingJournal{},
	})
	if err != nil {
		t.Fatalf("NewRPCEndpoint: %v", err)
	}
	defer ep.Close()
	if ep.wsTransport == nil {
		t.Fatal("expected dedicated wsTransport on RPCEndpoint")
	}
	if ep.wsTransport.ForceAttemptHTTP2 {
		t.Fatal("wsTransport must have ForceAttemptHTTP2=false")
	}
	if ep.wsTransport.TLSNextProto == nil || len(ep.wsTransport.TLSNextProto) != 0 {
		t.Fatalf("wsTransport.TLSNextProto = %#v, want non-nil empty map to disable h2 ALPN", ep.wsTransport.TLSNextProto)
	}
}
