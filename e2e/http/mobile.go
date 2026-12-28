package api

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

type Device struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Token string `json:"token"`
}

func DeviceCommand(root string, args ...string) []byte {
	cmd := runner.Isolated(runner.Binary(), root, append([]string{"device"}, args...)...)
	out, err := cmd.Output()
	check.That(err == nil, "device command failed: %v", err)
	return out
}

func Create(root, name string) Device {
	d := check.Decode[Device](DeviceCommand(root, "create", name))
	check.That(d.ID > 0 && d.Name == name && len(d.Token) >= 32, "invalid device registration")
	return d
}

// Only the test client and disposable simulators trust this CA. Its private
// key stays in memory. The leaf key is scoped to this library's lifetime.
func HTTPS(root string) *http.Client {
	check.OK(os.MkdirAll(root, 0700))
	now := time.Now()
	caKey := check.Must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Loom test CA"},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign,
	}
	rootDER := check.Must(x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey))
	cert := check.Must(x509.ParseCertificate(rootDER))
	leafKey := check.Must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	server := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der := check.Must(x509.CreateCertificate(rand.Reader, server, cert, &leafKey.PublicKey, caKey))
	key := check.Must(x509.MarshalPKCS8PrivateKey(leafKey))
	check.OK(os.WriteFile(filepath.Join(root, "root.cer"), rootDER, 0600))
	check.OK(os.WriteFile(filepath.Join(root, "cert.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	check.OK(os.WriteFile(filepath.Join(root, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600))
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return &http.Client{
		Transport: httpsTransport{transport}, Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type httpsTransport struct{ *http.Transport }

func (h httpsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Hostname() != "127.0.0.1" {
		return nil, http.ErrNotSupported
	}
	return h.Transport.RoundTrip(req)
}
