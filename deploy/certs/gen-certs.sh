#!/usr/bin/env bash
# Generate a private CA, a broker server certificate, and client certificates
# for sagax-agent and the sagax CLI.
set -euo pipefail

OUT_DIR=${1:-deploy/certs/out}
BROKER_IP=${BROKER_IP:-192.168.128.103}
BROKER_DNS=${BROKER_DNS:-broker.sagax.local}
DAYS=${DAYS:-3650}
# Extra comma-separated openssl SAN entries, for example
# "DNS:sagax-broker.sagax-system.svc,DNS:sagax-broker.sagax-system.svc.cluster.local".
BROKER_SANS=${BROKER_SANS:-}

umask 077
mkdir -p "$OUT_DIR"
cd "$OUT_DIR"

echo "Generating certificates in $OUT_DIR"
echo "  Broker IP:  $BROKER_IP"
echo "  Broker DNS: $BROKER_DNS"
if [[ -n "$BROKER_SANS" ]]; then
  echo "  Extra SANs: $BROKER_SANS"
fi

# Root CA
openssl ecparam -name prime256v1 -genkey -noout -out ca.key
openssl req -new -x509 -days "$DAYS" -sha256 \
  -key ca.key \
  -out ca.crt \
  -subj "/CN=Sagax Test CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign"

# Broker server certificate with SANs. Go requires the SAN to contain the
# address used by clients.
BROKER_SAN="DNS:localhost,DNS:${BROKER_DNS},IP:127.0.0.1,IP:::1,IP:${BROKER_IP}"
if [[ -n "$BROKER_SANS" ]]; then
  BROKER_SAN+=",${BROKER_SANS}"
fi
cat > broker.ext <<EOF
basicConstraints=CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=serverAuth
subjectAltName=${BROKER_SAN}
EOF
openssl ecparam -name prime256v1 -genkey -noout -out broker.key
openssl req -new -key broker.key -out broker.csr -subj "/CN=sagax-broker"
openssl x509 -req -days "$DAYS" -sha256 \
  -in broker.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -out broker.crt -extfile broker.ext

# Agent client certificate
cat > agent.ext <<EOF
basicConstraints=CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=clientAuth
EOF
openssl ecparam -name prime256v1 -genkey -noout -out agent.key
openssl req -new -key agent.key -out agent.csr -subj "/CN=sagax-agent/OU=agent"
openssl x509 -req -days "$DAYS" -sha256 \
  -in agent.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -out agent.crt -extfile agent.ext

# CLI client certificate
openssl ecparam -name prime256v1 -genkey -noout -out cli.key
openssl req -new -key cli.key -out cli.csr -subj "/CN=sagax-cli"
openssl x509 -req -days "$DAYS" -sha256 \
  -in cli.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -out cli.crt -extfile agent.ext

# OpenSSH user CA. The private key is mounted into sagaxd; the public key is
# installed in sshd TrustedUserCAKeys on every SSH target.
if command -v ssh-keygen >/dev/null 2>&1; then
  if [[ ! -f ssh_user_ca ]]; then
    ssh-keygen -t ed25519 -f ssh_user_ca -N '' -C sagax-ssh-ca >/dev/null
  fi
  chmod 600 ssh_user_ca
  chmod 644 ssh_user_ca.pub
fi

chmod 600 ca.key broker.key agent.key cli.key
chmod 644 ca.crt broker.crt agent.crt cli.crt
rm -f broker.csr agent.csr cli.csr broker.ext agent.ext ca.srl

echo "Generated:"
ls -l ca.crt broker.crt agent.crt cli.crt ca.key broker.key agent.key cli.key
if [[ -f ssh_user_ca.pub ]]; then
  ls -l ssh_user_ca ssh_user_ca.pub
fi
