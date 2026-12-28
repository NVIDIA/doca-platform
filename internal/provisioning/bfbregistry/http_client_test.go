/*
Copyright 2026 NVIDIA

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package bfbregistry

import (
	"context"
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
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestHTTPClient(t *testing.T) {
	ca := newTestCA(t)
	serverCertificate := ca.issue(t, 1, registryTLSServerName, x509.ExtKeyUsageServerAuth)
	firstClientCertificate := ca.issue(t, 2, ClientCertCommonName, x509.ExtKeyUsageClientAuth)
	secondClientCertificate := ca.issue(t, 3, ClientCertCommonName, x509.ExtKeyUsageClientAuth)

	requests := make(chan receivedRegistryRequest, 3)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		requests <- receivedRegistryRequest{
			method:            r.Method,
			path:              r.URL.Path,
			body:              body,
			clientCertificate: r.TLS.PeerCertificates[0].SerialNumber.Int64(),
		}
		switch r.Method {
		case http.MethodPut:
			w.WriteHeader(http.StatusCreated)
		case http.MethodHead:
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	server.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{serverCertificate.keyPair},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    ca.pool(),
	}
	server.StartTLS()
	defer server.Close()

	_, portString, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split test server address: %v", err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatalf("parse test server port: %v", err)
	}

	certDir := t.TempDir()
	ca.writeClientFiles(t, certDir, firstClientCertificate)
	trustDir := t.TempDir()
	if err := os.Remove(filepath.Join(certDir, "ca.crt")); err != nil {
		t.Fatalf("remove client Secret CA: %v", err)
	}
	client := NewHTTPClient(certDir)
	client.caTrustDir = trustDir
	client.uploadPort = port
	client.downloadPort = port

	const filePath = "/bfb/bfcfg/ns_dpu_uid"
	if err := client.Put(context.Background(), "127.0.0.1", filePath, []byte("bf.cfg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("put before CA bundle is mounted: got %v, want missing file error", err)
	}
	if err := os.WriteFile(filepath.Join(trustDir, "ca.crt"), ca.certPEM, 0600); err != nil {
		t.Fatalf("write CA bundle: %v", err)
	}
	if err := client.Put(context.Background(), "127.0.0.1", filePath, []byte("bf.cfg")); err != nil {
		t.Fatalf("put registry file: %v", err)
	}
	assertRegistryRequest(t, <-requests, http.MethodPut, filePath, "bf.cfg", 2)

	ca.writeClientFiles(t, certDir, secondClientCertificate)
	if err := client.Head(context.Background(), "127.0.0.1", filePath); err != nil {
		t.Fatalf("head registry file: %v", err)
	}
	assertRegistryRequest(t, <-requests, http.MethodHead, filePath, "", 3)

	if err := client.Delete(context.Background(), "127.0.0.1", filePath); err != nil {
		t.Fatalf("delete missing registry file: %v", err)
	}
	assertRegistryRequest(t, <-requests, http.MethodDelete, filePath, "", 3)
}

func TestSuccessfulRegistryResponse(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		statusCode int
		want       bool
	}{
		{name: "put created", method: http.MethodPut, statusCode: http.StatusCreated, want: true},
		{name: "head found", method: http.MethodHead, statusCode: http.StatusOK, want: true},
		{name: "head no content", method: http.MethodHead, statusCode: http.StatusNoContent, want: false},
		{name: "delete missing", method: http.MethodDelete, statusCode: http.StatusNotFound, want: true},
		{name: "server error", method: http.MethodPut, statusCode: http.StatusInternalServerError, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := successfulRegistryResponse(test.method, test.statusCode); got != test.want {
				t.Fatalf("successfulRegistryResponse(%q, %d) = %t, want %t",
					test.method, test.statusCode, got, test.want)
			}
		})
	}
}

type receivedRegistryRequest struct {
	method            string
	path              string
	body              []byte
	clientCertificate int64
}

func assertRegistryRequest(
	t *testing.T,
	got receivedRegistryRequest,
	method string,
	path string,
	body string,
	clientCertificate int64,
) {
	t.Helper()
	if got.method != method || got.path != path || string(got.body) != body ||
		got.clientCertificate != clientCertificate {
		t.Fatalf("unexpected request: %#v", got)
	}
}

type testCA struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
	certPEM     []byte
}

type testCertificate struct {
	keyPair tls.Certificate
	certPEM []byte
	keyPEM  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(100),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}
	return &testCA{
		certificate: certificate,
		key:         key,
		certPEM:     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

func (ca *testCA) issue(t *testing.T, serial int64, commonName string, usage x509.ExtKeyUsage) testCertificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate certificate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: commonName},
		DNSNames:     []string{commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.certificate, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal certificate key: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	keyPair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("load certificate key pair: %v", err)
	}
	return testCertificate{keyPair: keyPair, certPEM: certPEM, keyPEM: keyPEM}
}

func (ca *testCA) pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(ca.certificate)
	return pool
}

func (ca *testCA) writeClientFiles(t *testing.T, dir string, certificate testCertificate) {
	t.Helper()
	files := map[string][]byte{
		"ca.crt":  ca.certPEM,
		"tls.crt": certificate.certPEM,
		"tls.key": certificate.keyPEM,
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}
