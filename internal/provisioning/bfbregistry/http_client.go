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
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

const (
	registryTLSServerName  = "bfb-registry"
	registryRequestTimeout = 10 * time.Second

	// The upload configuration below is shared by the DPF Operator, which deploys the node-local
	// layout, and the provisioning controller, which uploads per-DPU files to registry replicas.
	// It must match config/bfb_registry.
	// UploadContainerPort is the port of the upload server of a node-local registry Pod. It is not
	// part of the Service: the provisioning controller connects to every Pod by its IP.
	UploadContainerPort = 8444

	// ClientCertName is the Certificate of the provisioning controller for the upload server.
	ClientCertName = "dpf-provisioning-registry-client-cert"
	// ClientCertSecretName is the Secret of ClientCertName.
	ClientCertSecretName = "dpf-provisioning-registry-client-secret"
	// ClientCertCommonName is the only common name the upload server accepts.
	ClientCertCommonName = "dpf-provisioning-controller"
	// DefaultClientCertDir is where ClientCertSecretName is mounted into the provisioning
	// controller.
	DefaultClientCertDir = "/etc/dpf/registry-client-cert"
	// DefaultCATrustBundleDir is where the CA bundle used to verify registry servers is mounted.
	// Unlike the client Certificate Secret, this bundle contains every trusted root during CA
	// rotation.
	DefaultCATrustBundleDir = "/etc/dpf/registry-ca"
)

// Client writes and verifies per-DPU files on registry replicas.
type Client interface {
	Put(ctx context.Context, podIP, filePath string, content []byte) error
	Head(ctx context.Context, podIP, filePath string) error
	Delete(ctx context.Context, podIP, filePath string) error
}

// HTTPClient connects directly to registry Pod IPs. It reloads its certificates for every request
// so cert-manager renewals do not require a provisioning-controller restart.
type HTTPClient struct {
	clientCertDir string
	caTrustDir    string
	uploadPort    int
	downloadPort  int
}

// NewHTTPClient creates a registry client that loads its client certificate from
// clientCertDir and the registry CA bundle from DefaultCATrustBundleDir for every request.
func NewHTTPClient(clientCertDir string) *HTTPClient {
	return &HTTPClient{
		clientCertDir: clientCertDir,
		caTrustDir:    DefaultCATrustBundleDir,
		uploadPort:    UploadContainerPort,
		downloadPort:  HTTPSContainerPort,
	}
}

// Put uploads content to filePath on a registry replica through the authenticated upload port.
func (c *HTTPClient) Put(ctx context.Context, podIP, filePath string, content []byte) error {
	return c.do(ctx, http.MethodPut, podIP, c.uploadPort, filePath, bytes.NewReader(content))
}

// Head verifies that filePath can be served by a registry replica through its download port.
func (c *HTTPClient) Head(ctx context.Context, podIP, filePath string) error {
	return c.do(ctx, http.MethodHead, podIP, c.downloadPort, filePath, nil)
}

// Delete removes filePath from a registry replica through the authenticated upload port.
func (c *HTTPClient) Delete(ctx context.Context, podIP, filePath string) error {
	return c.do(ctx, http.MethodDelete, podIP, c.uploadPort, filePath, nil)
}

func (c *HTTPClient) do(
	ctx context.Context,
	method string,
	podIP string,
	port int,
	filePath string,
	body io.Reader,
) error {
	tlsConfig, err := c.tlsConfig()
	if err != nil {
		return err
	}
	endpoint := url.URL{
		Scheme: "https",
		Host:   net.JoinHostPort(podIP, fmt.Sprint(port)),
		Path:   filePath,
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return fmt.Errorf("create registry request: %w", err)
	}

	httpClient := &http.Client{
		Timeout: registryRequestTimeout,
		Transport: &http.Transport{
			TLSClientConfig:   tlsConfig,
			DisableKeepAlives: true,
		},
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("%s registry file %s on %s: %w", method, filePath, podIP, err)
	}
	defer func() {
		_ = response.Body.Close()
	}()

	if !successfulRegistryResponse(method, response.StatusCode) {
		return &httpResponseError{
			Method:     method,
			FilePath:   filePath,
			PodIP:      podIP,
			StatusCode: response.StatusCode,
		}
	}
	return nil
}

func successfulRegistryResponse(method string, statusCode int) bool {
	if method == http.MethodHead {
		return statusCode == http.StatusOK
	}
	if method == http.MethodDelete && statusCode == http.StatusNotFound {
		return true
	}
	return statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices
}

func (c *HTTPClient) tlsConfig() (*tls.Config, error) {
	certificate, err := tls.LoadX509KeyPair(
		filepath.Join(c.clientCertDir, "tls.crt"),
		filepath.Join(c.clientCertDir, "tls.key"),
	)
	if err != nil {
		return nil, fmt.Errorf("load registry client certificate: %w", err)
	}
	caData, err := os.ReadFile(filepath.Join(c.caTrustDir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("read registry CA certificate: %w", err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caData) {
		return nil, fmt.Errorf("registry CA certificate is invalid")
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		ServerName:   registryTLSServerName,
		RootCAs:      caPool,
		Certificates: []tls.Certificate{certificate},
	}, nil
}

type httpResponseError struct {
	Method     string
	FilePath   string
	PodIP      string
	StatusCode int
}

func (e *httpResponseError) Error() string {
	return fmt.Sprintf("%s registry file %s on %s returned HTTP %d",
		e.Method, e.FilePath, e.PodIP, e.StatusCode)
}
