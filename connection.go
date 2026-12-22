package main

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"time"

	as "github.com/aerospike/aerospike-client-go/v8"
)

func (s serviceConf) connectionPolicy() (*as.ClientPolicy, *as.Host, error) {
	policy := as.NewClientPolicy()
	seed := as.NewHost(s.AerospikeAddr, s.AerospikePort)
	switch s.AuthMode {
	case "":
		if s.TLSName != "" || s.TLSCAFile != "" || s.TLSCertFile != "" || s.TLSKeyFile != "" {
			return nil, nil, fmt.Errorf("TLS settings require authMode: pki")
		}
		if s.Username != "" {
			policy.User = s.Username
			policy.Password = s.Password
			policy.IdleTimeout = 55 * time.Second
		}
	case "pki":
		if s.Username != "" || s.Password != "" {
			return nil, nil, fmt.Errorf("omit username and password with authMode: pki")
		}
		if s.TLSName == "" || s.TLSCAFile == "" || s.TLSCertFile == "" || s.TLSKeyFile == "" {
			return nil, nil, fmt.Errorf("authMode: pki requires tlsName, tlsCAFile, tlsCertFile and tlsKeyFile")
		}
		if s.AerospikePort < 1 || s.AerospikePort > 65535 {
			return nil, nil, fmt.Errorf("authMode: pki requires a valid Aerospike TLS service port")
		}
		caPEM, err := os.ReadFile(s.TLSCAFile)
		if err != nil {
			return nil, nil, fmt.Errorf("read tlsCAFile: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(caPEM) {
			return nil, nil, fmt.Errorf("tlsCAFile contains no PEM certificates")
		}
		certificate, err := tls.LoadX509KeyPair(s.TLSCertFile, s.TLSKeyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("load Aerospike client certificate and key: %w", err)
		}
		seed.TLSName = s.TLSName
		policy.AuthMode = as.AuthModePKI
		policy.IdleTimeout = 55 * time.Second
		policy.TlsConfig = &tls.Config{
			RootCAs:      roots,
			Certificates: []tls.Certificate{certificate},
		}
	default:
		return nil, nil, fmt.Errorf("unsupported Aerospike authMode %q", s.AuthMode)
	}
	return policy, seed, nil
}
