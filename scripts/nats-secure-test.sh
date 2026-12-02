#!/usr/bin/env bash
# Prepares a NATS server for the secure-NATS integration test (ADR-0018):
# a throwaway CA, a server certificate for localhost and a client
# certificate for CN=bp-hub, and a nats-server config that requires mutual
# TLS and gives that client exactly the hub's documented permissions
# (deploy/nats/hub-permissions.conf).
#
#   scripts/nats-secure-test.sh DIR [PORT]
#
# Then run nats-server -c DIR/nats.conf (or mount DIR at the same path in a
# container), and the integration tests with the variables in DIR/env.
# Test use only: the keys are unprotected.
set -euo pipefail

dir=${1:?usage: $0 DIR [PORT]}
port=${2:-4223}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$dir/js"
dir=$(cd "$dir" && pwd)
cd "$dir"

key() { openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$1" 2>/dev/null; }

key ca.key
openssl req -x509 -new -key ca.key -sha256 -days 2 -subj "/CN=bp-test-nats-ca" -out ca.crt

key server.key
openssl req -new -key server.key -subj "/CN=localhost" -out server.csr
printf 'subjectAltName=DNS:localhost,IP:127.0.0.1\nextendedKeyUsage=serverAuth\n' > server.ext
openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 2 -sha256 -extfile server.ext -out server.crt 2>/dev/null

key client.key
openssl req -new -key client.key -subj "/CN=bp-hub" -out client.csr
printf 'extendedKeyUsage=clientAuth\n' > client.ext
openssl x509 -req -in client.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 2 -sha256 -extfile client.ext -out client.crt 2>/dev/null

cp "$root/deploy/nats/hub-permissions.conf" .
cat > nats.conf <<EOF
port: $port
jetstream { store_dir: "$dir/js" }
tls {
  cert_file: "$dir/server.crt"
  key_file: "$dir/server.key"
  ca_file: "$dir/ca.crt"
  # The client certificate is the identity: its subject names the user.
  verify_and_map: true
}
include hub-permissions.conf
accounts {
  BLUEPRINT {
    jetstream: enabled
    users = [ { user: "CN=bp-hub", permissions: \$BP_HUB_PERMISSIONS } ]
  }
}
EOF

cat > env <<EOF
BP_TEST_NATS_SECURE_URL=tls://localhost:$port
BP_TEST_NATS_CA=$dir/ca.crt
BP_TEST_NATS_CERT=$dir/client.crt
BP_TEST_NATS_KEY=$dir/client.key
EOF
echo "secure NATS config in $dir (port $port)"
