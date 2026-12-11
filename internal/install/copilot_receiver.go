package install

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

func copilotReceiverEnabled(config map[string]any) bool {
	r, ok := config["receiver"].(map[string]any)
	if !ok || isCopilotReceiverReference(r) {
		return false
	}
	enabled, exists := r["enabled"].(bool)
	return !exists || enabled
}

// prepareCopilotReceiver only prepares in-memory writes. Product documents are
// validated by InstallCopilot before any generated certificate is written.
func prepareCopilotReceiver(home string, config map[string]any, configure bool) (map[string][]byte, error) {
	raw, present := config["receiver"]
	if !present {
		if !configure {
			return nil, nil // Preserve the previous FILE installation on update.
		}
		raw = map[string]any{"enabled": true}
		config["receiver"] = raw
	}
	r, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("Copilot receiver must be an object")
	}
	if isCopilotReceiverReference(r) {
		return nil, nil
	}
	if value, exists := r["enabled"]; exists {
		if _, ok := value.(bool); !ok {
			return nil, errors.New("Copilot receiver.enabled must be a boolean")
		}
	}
	if !copilotReceiverEnabled(config) {
		return nil, nil
	}
	managed := agentfiles.Directory(home, "copilot")
	defaults := map[string]string{
		"caFile":   filepath.Join(managed, "tls", "ca.pem"),
		"certFile": filepath.Join(managed, "tls", "server.pem"),
		"keyFile":  filepath.Join(managed, "tls", "server-key.pem"),
	}
	listen := firstJSONObjectString(r, "listen")
	if listen == "" {
		if !configure {
			return nil, errors.New("Copilot receiver.listen is missing; reinstall to configure the receiver")
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("select Copilot loopback receiver port: %w", err)
		}
		listen = listener.Addr().String()
		if err := listener.Close(); err != nil {
			return nil, err
		}
		r["listen"] = listen
	}
	host, port, err := net.SplitHostPort(listen)
	portNumber, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || portNumber < 1 || portNumber > 65535 || !copilotLoopbackHost(host) {
		return nil, errors.New("Copilot receiver.listen must be a loopback host and nonzero port")
	}
	endpoint := firstJSONObjectString(r, "endpoint")
	if endpoint == "" {
		if !configure {
			return nil, errors.New("Copilot receiver.endpoint is missing; reinstall to configure the receiver")
		}
		endpoint = "http://" + net.JoinHostPort(host, port)
		r["endpoint"] = endpoint
	}
	u, parseErr := url.Parse(endpoint)
	if parseErr != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Hostname() != host || u.Port() != port || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("Copilot receiver.endpoint must be a matching loopback HTTP or HTTPS base URL")
	}
	if configure && u.Scheme == "https" && filepath.Clean(firstJSONObjectString(r, "caFile")) == filepath.Clean(defaults["caFile"]) {
		// An explicit reinstall simplifies the previous connector-owned TLS
		// setup. Configuration-preserving updates never change this endpoint.
		u.Scheme = "http"
		r["endpoint"] = u.String()
		for key := range defaults {
			delete(r, key)
		}
	}
	token := firstJSONObjectString(r, "token")
	if token == "" {
		if !configure {
			return nil, errors.New("Copilot receiver.token is missing; reinstall to configure the receiver")
		}
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
		token = base64.RawURLEncoding.EncodeToString(secret)
		r["token"] = token
	}
	if len(token) < 16 || strings.ContainsAny(token, ",\r\n\t ") {
		return nil, errors.New("Copilot receiver.token must contain at least 16 characters and no separators or whitespace")
	}
	if u.Scheme == "http" {
		return nil, nil
	}
	for key, value := range defaults {
		if firstJSONObjectString(r, key) == "" {
			if !configure {
				return nil, fmt.Errorf("Copilot receiver.%s is missing; reinstall to configure the receiver", key)
			}
			r[key] = value
		}
	}
	paths := make(map[string]string)
	for key := range defaults {
		path := firstJSONObjectString(r, key)
		if strings.HasPrefix(path, "~/") {
			path = filepath.Join(home, path[2:])
		}
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("Copilot receiver.%s must be an absolute path", key)
		}
		paths[key] = path
	}
	if err := validateCopilotCertificateFiles(paths, host); err == nil {
		return nil, nil
	} else if !configure {
		return nil, fmt.Errorf("Copilot receiver certificates require an explicit reinstall: %w", err)
	}
	for key, path := range paths {
		if filepath.Clean(path) != filepath.Clean(defaults[key]) {
			return nil, fmt.Errorf("Copilot custom receiver certificate %s is missing or invalid; it will not be overwritten", path)
		}
	}
	return newCopilotCertificates(paths, filepath.Join(managed, "tls", "ca-key.pem"))
}

func copilotLoopbackHost(host string) bool {
	return host == "localhost" || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
}

func validateCopilotCertificateFiles(paths map[string]string, host string) error {
	pair, err := tls.LoadX509KeyPair(paths["certFile"], paths["keyFile"])
	if err != nil {
		return err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	ca, err := os.ReadFile(paths["caFile"])
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return errors.New("invalid Copilot receiver CA")
	}
	_, err = leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: pool, CurrentTime: time.Now().Add(24 * time.Hour)})
	return err
}

func newCopilotCertificates(paths map[string]string, caKeyPath string) (map[string][]byte, error) {
	serial := func() (*big.Int, error) { return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128)) }
	var ca *x509.Certificate
	var signer crypto.Signer
	writes := map[string][]byte{}
	// A healthy managed CA remains stable when its leaf certificate is renewed.
	if caPEM, err := os.ReadFile(paths["caFile"]); err == nil {
		if block, _ := pem.Decode(caPEM); block != nil {
			candidate, parseErr := x509.ParseCertificate(block.Bytes)
			keyPEM, keyErr := os.ReadFile(caKeyPath)
			keyBlock, _ := pem.Decode(keyPEM)
			if parseErr == nil && keyErr == nil && keyBlock != nil && candidate.IsCA && candidate.NotAfter.After(time.Now().AddDate(1, 0, 1)) {
				if key, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes); err == nil {
					if keySigner, ok := key.(crypto.Signer); ok {
						public, _ := x509.MarshalPKIXPublicKey(keySigner.Public())
						if string(public) == string(candidate.RawSubjectPublicKeyInfo) {
							ca, signer = candidate, keySigner
						}
					}
				}
			}
		}
	}
	if ca == nil {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		number, err := serial()
		if err != nil {
			return nil, err
		}
		template := &x509.Certificate{SerialNumber: number, Subject: pkix.Name{CommonName: "obs-agent-connector local Copilot CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
		der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
		if err != nil {
			return nil, err
		}
		ca, err = x509.ParseCertificate(der)
		if err != nil {
			return nil, err
		}
		signer = key
		private, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, err
		}
		writes[paths["caFile"]] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		writes[caKeyPath] = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	number, err := serial()
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{SerialNumber: number, Subject: pkix.Name{CommonName: "localhost"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0), DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, key.Public(), signer)
	if err != nil {
		return nil, err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	writes[paths["certFile"]] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	writes[paths["keyFile"]] = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})
	return writes, nil
}

func writeCopilotReceiverStart(dir, executable, configFile string) error {
	shQuote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	psQuote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
	sh := "#!/bin/sh\n# Keep this foreground receiver running while testing Copilot telemetry.\nexec " + shQuote(executable) + " serve copilot --config " + shQuote(configFile) + "\n"
	ps := "# Keep this foreground receiver running while testing Copilot telemetry.\n& " + psQuote(executable) + " serve copilot --config " + psQuote(configFile) + "\nexit $LASTEXITCODE\n"
	if err := writeCopilotBytes(filepath.Join(dir, "start-receiver.sh"), []byte(sh), 0o700); err != nil {
		return err
	}
	return writeCopilotBytes(filepath.Join(dir, "start-receiver.ps1"), []byte(ps), 0o600)
}
