package service

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/iodesystems/raglit/attest"
)

// TestTLSSidecarTrustBoundary proves the TLS sidecar's trust boundary: an
// ephemeral CA and leaf generated in this test, served through the production
// ListenOn/Serve path, are trusted only by a client that is handed the CA.
//
// A client with the CA in its (in-memory) root pool gets the review UI and a
// 206 range response for the recording. A client with no CA, and a client
// trusting a different ephemeral CA, are both rejected at the handshake.
// Nothing here touches a host trust store: the CA lives only in a TempDir
// file and in the test clients' root pools.
func TestTLSSidecarTrustBoundary(t *testing.T) {
	newCA := func(t *testing.T, commonName string) (cert *x509.Certificate, key *ecdsa.PrivateKey, certPEM []byte) {
		t.Helper()
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          new(big.Int).Add(serial, big.NewInt(1)),
			Subject:               pkix.Name{CommonName: commonName},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			IsCA:                  true,
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
			BasicConstraintsValid: true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
		if err != nil {
			t.Fatal(err)
		}
		cert, err = x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert, k, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}

	issueLeaf := func(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey) (certPEM, keyPEM []byte) {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: new(big.Int).Add(serial, big.NewInt(1)),
			Subject:      pkix.Name{CommonName: "localhost"},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	}

	// A fixture root holding one recording of known bytes, so a range
	// response can be checked byte-for-byte rather than just by status.
	root := t.TempDir()
	recording := make([]byte, 64)
	for i := range recording {
		recording[i] = byte('a' + i%26)
	}
	if err := os.WriteFile(filepath.Join(root, "hearing.wav"), recording, 0o644); err != nil {
		t.Fatal(err)
	}

	svc := &Service{Root: root, Ident: account{principal: "acct:test", perms: full(attest.PermRead)}}
	router := chi.NewRouter()
	api := humachi.New(router, huma.DefaultConfig("attest-tls-test", "test"))
	if err := svc.Register(api, "/api"); err != nil {
		t.Fatal(err)
	}
	router.Method(http.MethodGet, "/", svc.UI("/api", "/source"))
	router.Method(http.MethodGet, "/source", svc.AssetBytes())

	// Generate the CA and leaf, and write the leaf pair to files for Serve
	// (which loads its certificate from disk, as a host would).
	caCert, caKey, caPEM := newCA(t, "raglit test CA")
	leafCertPEM, leafKeyPEM := issueLeaf(t, caCert, caKey)
	writePEM := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	certFile := writePEM("leaf.pem", leafCertPEM)
	keyFile := writePEM("leaf-key.pem", leafKeyPEM)
	if err := os.WriteFile(filepath.Join(t.TempDir(), "ca.pem"), caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	ln, baseURL, err := ListenOn("127.0.0.1", "0", true)
	if err != nil {
		t.Fatal(err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- Serve(ln, router, certFile, keyFile) }()
	t.Cleanup(func() {
		_ = ln.Close()
		// Closing the listener ends Serve with a closed-connection error;
		// any other error means the sidecar never actually served.
		if err := <-serveErr; err != nil && !strings.Contains(err.Error(), "use of closed network connection") {
			t.Errorf("Serve returned: %v", err)
		}
	})

	clientFor := func(caPEM []byte) *http.Client {
		t.Helper()
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			t.Fatal("CA PEM did not parse")
		}
		return &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool},
		}}
	}
	do := func(t *testing.T, c *http.Client, url string, headers map[string]string) (int, http.Header, []byte, error) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := c.Do(req)
		if err != nil {
			return 0, nil, nil, err
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, res.Header, body, nil
	}
	reject := func(t *testing.T, what string, c *http.Client, url string) {
		t.Helper()
		_, _, _, err := do(t, c, url, nil)
		if err == nil {
			t.Fatalf("%s: request succeeded; the trust boundary does not hold", what)
		}
		var unknown x509.UnknownAuthorityError
		if !errors.As(err, &unknown) {
			t.Errorf("%s: rejected, but not as an unknown-authority error: %v", what, err)
		}
	}

	trusting := clientFor(caPEM)

	// Positive: the CA-trusting client gets the UI, with the host's API and
	// asset bases injected and no placeholder left behind.
	status, header, body, err := do(t, trusting, baseURL+"/", nil)
	if err != nil {
		t.Fatalf("trusting client: UI request failed: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("trusting client: UI status = %d, want 200", status)
	}
	if ct := header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("trusting client: UI Content-Type = %q, want text/html", ct)
	}
	if !bytes.Contains(body, []byte("<title>attest</title>")) {
		t.Errorf("trusting client: UI body is not the review page")
	}
	if bytes.Contains(body, []byte("__ATTEST_API__")) || bytes.Contains(body, []byte("__ATTEST_ASSET__")) {
		t.Errorf("trusting client: UI still contains an unsubstituted mount placeholder")
	}

	// Positive: the CA-trusting client gets a 206 for exactly the requested
	// slice of the recording.
	status, header, body, err = do(t, trusting, baseURL+"/source?asset=hearing.wav", map[string]string{"Range": "bytes=10-19"})
	if err != nil {
		t.Fatalf("trusting client: range request failed: %v", err)
	}
	if status != http.StatusPartialContent {
		t.Fatalf("trusting client: range status = %d, want 206", status)
	}
	if got, want := header.Get("Content-Range"), "bytes 10-19/64"; got != want {
		t.Errorf("trusting client: Content-Range = %q, want %q", got, want)
	}
	if !bytes.Equal(body, recording[10:20]) {
		t.Errorf("trusting client: range body = %q, want %q", body, recording[10:20])
	}

	// Negative: a client with no test CA (the host system pool, which must
	// not contain the ephemeral CA) is rejected on both routes.
	reject(t, "no-CA client (UI)", http.DefaultClient, baseURL+"/")
	reject(t, "no-CA client (range)", http.DefaultClient, baseURL+"/source?asset=hearing.wav")

	// Negative: trusting a different ephemeral CA does not help — only this
	// server's CA is the boundary.
	_, _, otherCAPEM := newCA(t, "raglit other test CA")
	reject(t, "wrong-CA client", clientFor(otherCAPEM), baseURL+"/")
}
