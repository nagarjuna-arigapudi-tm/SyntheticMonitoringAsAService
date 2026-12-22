#!/usr/bin/env bash
# Development PKI for mutual TLS between monitoring centers and the liaison
# manager. Production should use your corporate CA / cert-manager instead.
#
#   gen-dev-certs.sh <out-dir> <liaison-host[,host2,...]> [center-name ...]
#
# Creates ca.crt/ca.key, liaison.crt/key (server) and one client certificate
# per center with CN = center name (the liaison checks CN/SAN == center).
set -euo pipefail
OUT=${1:?out dir}; HOST=${2:?liaison host}; shift 2
mkdir -p "$OUT"; cd "$OUT"
if [ ! -f ca.key ]; then
  openssl req -x509 -newkey rsa:3072 -nodes -days 825 -subj "/CN=synmon-dev-ca" -keyout ca.key -out ca.crt 2>/dev/null
fi
if [ ! -f liaison.key ]; then
  CN=${HOST%%,*}
  SANS=$(echo "$HOST" | tr ',' '\n' | sed 's/^/DNS:/' | paste -sd, -)
  openssl req -newkey rsa:2048 -nodes -subj "/CN=$CN" -keyout liaison.key -out liaison.csr 2>/dev/null
  printf "subjectAltName=%s,DNS:localhost,IP:127.0.0.1\nextendedKeyUsage=serverAuth\n" "$SANS" > liaison.ext
  openssl x509 -req -in liaison.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 397 -extfile liaison.ext -out liaison.crt 2>/dev/null
  rm -f liaison.csr liaison.ext
fi
for C in "$@"; do
  [ -f "center-$C.key" ] && continue
  openssl req -newkey rsa:2048 -nodes -subj "/CN=$C" -keyout "center-$C.key" -out "center-$C.csr" 2>/dev/null
  printf "subjectAltName=DNS:%s\nextendedKeyUsage=clientAuth\n" "$C" > "center-$C.ext"
  openssl x509 -req -in "center-$C.csr" -CA ca.crt -CAkey ca.key -CAcreateserial -days 397 -extfile "center-$C.ext" -out "center-$C.crt" 2>/dev/null
  rm -f "center-$C.csr" "center-$C.ext"
done
chmod 600 ./*.key
echo "certificates in $(pwd): $(ls)"
