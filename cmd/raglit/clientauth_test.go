package main

import "testing"

// TestTrustDaemonIgnoresNonHTTPBases: the daemon's /mcp handler builds
// handlers per request with a fresh raglit-loop://<handle> base. Trusting
// those handles would grow daemonHosts without bound, and the loop needs
// no trust — mcpLoop injects the token in-process. http/https bases are
// still trusted.
func TestTrustDaemonIgnoresNonHTTPBases(t *testing.T) {
	handle := "htrustdaemonloopguard"
	if _, ok := daemonHosts.Load(handle); ok {
		t.Fatalf("handle %q already trusted before test", handle)
	}
	trustDaemon("raglit-loop://" + handle)
	// The path that actually creates loop bases: building handlers for one.
	_ = daemonToolHandlersFor("raglit-loop://"+handle, 8, clientView{})
	if _, ok := daemonHosts.Load(handle); ok {
		t.Fatalf("trustDaemon stored raglit-loop handle %q in daemonHosts", handle)
	}
	trustDaemon("http://trustdaemon-http.example.invalid:8443")
	trustDaemon("https://trustdaemon-https.example.invalid:8443")
	// Assert by host directly (both bases above share no other state).
	if _, ok := daemonHosts.Load("trustdaemon-http.example.invalid:8443"); !ok {
		t.Fatal("http base was not trusted")
	}
	if _, ok := daemonHosts.Load("trustdaemon-https.example.invalid:8443"); !ok {
		t.Fatal("https base was not trusted")
	}
}
