#!/usr/bin/env bash
# Runs only in the disposable test runner. The database sees server files only.
set -euo pipefail
cd /tmp
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 \
  -subj /CN=test-ca -keyout ca.key -out /pki/ca.pem
for name in exporter admin reader unknown; do
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
    -subj "/CN=$name" -addext "subjectAltName=DNS:$name" -keyout "$name.key" -out "$name.csr"
  openssl x509 -req -in "$name.csr" -CA /pki/ca.pem -CAkey ca.key -CAserial /tmp/serial \
    -CAcreateserial -copy_extensions copy -days 1 -out "$name.pem"
done
mv exporter.key exporter.pem /pki/
