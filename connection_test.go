package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	as "github.com/aerospike/aerospike-client-go/v8"
	"gopkg.in/yaml.v3"
)

func TestConnectionPolicyLegacy(t *testing.T) {
	for _, cfg := range []serviceConf{
		{AerospikeAddr: "127.0.0.1", AerospikePort: 3000},
		{AerospikeAddr: "127.0.0.1", AerospikePort: 3000, Username: "exporter", Password: "example"},
	} {
		policy, seed, err := cfg.connectionPolicy()
		if err != nil {
			t.Fatal(err)
		}
		if policy.User != cfg.Username || policy.Password != cfg.Password || policy.TlsConfig != nil || seed.Port != 3000 {
			t.Fatal("legacy connection settings changed")
		}
	}
}

func TestConnectionPolicyPKI(t *testing.T) {
	const input = `service:
  authMode: pki
  aerospikePort: 4333
  tlsName: database.example
  tlsCAFile: localhost.crt
  tlsCertFile: localhost.crt
  tlsKeyFile: localhost.key
  autoDiscover: true
`
	var cfg conf
	decoder := yaml.NewDecoder(strings.NewReader(input))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	cfg.setDefaults()
	cfg.Service.TLSCAFile = filepath.Join(t.TempDir(), cfg.Service.TLSCAFile)
	if err := os.WriteFile(cfg.Service.TLSCAFile, []byte("invalid PEM"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cfg.Service.connectionPolicy(); err == nil || !strings.Contains(err.Error(), "no PEM certificates") {
		t.Fatalf("expected invalid CA error, got %v", err)
	}
	cfg.Service.Password = "example"
	if _, _, err := cfg.Service.connectionPolicy(); err == nil || !strings.Contains(err.Error(), "omit username and password") {
		t.Fatalf("expected conflicting credentials error, got %v", err)
	}
	cfg.Service.Password = ""
	cfg.Service.TLSName = ""
	if _, _, err := cfg.Service.connectionPolicy(); err == nil || !strings.Contains(err.Error(), "requires tlsName") {
		t.Fatalf("expected missing TLS name error, got %v", err)
	}
	cfg.Service.TLSName = "database.example"
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(1)}
	certDER, err := x509.CreateCertificate(rand.Reader, leaf, leaf, publicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Service.TLSCertFile = cfg.Service.TLSCAFile
	cfg.Service.TLSKeyFile = filepath.Join(t.TempDir(), cfg.Service.TLSKeyFile)
	if err := os.WriteFile(cfg.Service.TLSCertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Service.TLSKeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	policy, seed, err := cfg.Service.connectionPolicy()
	if err != nil {
		t.Fatal(err)
	}
	if policy.AuthMode != as.AuthModePKI || policy.User != "" || policy.Password != "" || seed.Port != 4333 || seed.TLSName != "database.example" {
		t.Fatal("incorrect PKI seed or authentication policy")
	}
	if policy.TlsConfig == nil || policy.TlsConfig.InsecureSkipVerify || policy.TlsConfig.RootCAs == nil || len(policy.TlsConfig.Certificates) != 1 {
		t.Fatal("expected certificate authentication and server verification")
	}
}

func TestInvalidConnectionSettings(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.pem")
	for _, tc := range []struct {
		cfg serviceConf
		msg string
	}{
		{serviceConf{TLSName: "db"}, "TLS settings require"},
		{serviceConf{AuthMode: "invalid"}, "unsupported"},
		{serviceConf{AuthMode: "pki", TLSName: "db", TLSCAFile: missing, TLSCertFile: missing, TLSKeyFile: missing, AerospikePort: 65536}, "valid Aerospike TLS service port"},
		{serviceConf{AuthMode: "pki", TLSName: "db", TLSCAFile: missing, TLSCertFile: missing, TLSKeyFile: missing, AerospikePort: 4333}, "read tlsCAFile"},
	} {
		if _, _, err := tc.cfg.connectionPolicy(); err == nil || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("want %q, got %v", tc.msg, err)
		}
	}
}
