# shellcheck shell=bash
# Sourced by the installers' tests: the certificates a server can have, in
# $FAKE_CERTS. self is the one a standalone makes, signed is from a control
# plane, whose ca.crt it came with, and own/ is the folder of a standalone of
# the first releases, which had a CA of its own.

FAKE_CERTS="$(mktemp -d)"
fake_certs_remove() { rm -rf -- "${FAKE_CERTS:?}"; }
(
    cd "$FAKE_CERTS" && mkdir own || exit 1
    newkey() { openssl ecparam -name prime256v1 -genkey -noout -out "$1"; }
    newca() { newkey "$1/ca.key" && openssl req -x509 -new -key "$1/ca.key" -subj "/CN=Test CA" -days 3650 -out "$1/ca.crt"; }
    sign() { openssl req -new -key "$2" -subj "/CN=srv-1" | openssl x509 -req -CA "$1/ca.crt" -CAkey "$1/ca.key" -set_serial 7 -days 3650 -out "$3"; }
    newkey agent.key && openssl req -x509 -new -key agent.key -subj "/CN=srv-1" -days 3650 -out self.crt &&
        mkdir cloud && newca cloud && sign cloud agent.key signed.crt && newca own && cp agent.key own && sign own agent.key own/agent.crt
) 2>/dev/null || { echo "fake_certs.sh: openssl could not make the certificates" >&2; exit 1; }

# put_certs KIND FOLDER: what a server of that kind has there.
put_certs() {
    mkdir -p "$2"
    [ "$1" = none ] || [ "$1" = ca-only ] || cp "$FAKE_CERTS/agent.key" "$2/agent.key"
    case "$1" in
        none|key-only) ;;
        self)    cp "$FAKE_CERTS/self.crt" "$2/agent.crt" ;;
        signed)  cp "$FAKE_CERTS/signed.crt" "$2/agent.crt" ;;
        ca-only) cp "$FAKE_CERTS/cloud/ca.crt" "$2/ca.crt" ;;
        cloud)   cp "$FAKE_CERTS/signed.crt" "$2/agent.crt"; cp "$FAKE_CERTS/cloud/ca.crt" "$2/ca.crt" ;;
        own)     cp "$FAKE_CERTS/own"/* "$2/" ;;
        # Such a server, connected: its CA's key stays behind.
        own-connected) cp "$FAKE_CERTS/own/ca.key" "$2/ca.key"; cp "$FAKE_CERTS/signed.crt" "$2/agent.crt"; cp "$FAKE_CERTS/cloud/ca.crt" "$2/ca.crt" ;;
        *) echo "put_certs: $1" >&2; return 1 ;;
    esac
}
