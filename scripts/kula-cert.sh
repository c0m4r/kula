#!/usr/bin/env bash
# kula-cert.sh: keys, certificates, signing requests and a certificate
# authority for Kula's HTTPS listener (web.tls), made with openssl.
#
# It runs the commands of docs/user/17-https.md, which explains each choice:
# every key type Kula presents, a self-signed certificate, a CA of your own
# and the certificates it signs, and a request for a CA elsewhere. Nothing is
# installed and nothing needs root: the files are written where you say, and
# the commands that install them are printed.
#
# Run it without arguments for the usage.

set -euo pipefail
umask 077

PROG=${0##*/}

KEY_FILE=privkey.pem     # the server's private key (web.tls.key)
CERT_FILE=fullchain.pem  # the server's certificate (web.tls.cert)
CSR_FILE=kula.csr        # the signing request
CA_KEY_FILE=kula-ca.key  # the CA's private key: never on a monitored host
CA_CERT_FILE=kula-ca.pem # the CA's certificate: goes to every device

# The longest Apple's platforms accept for a certificate their user trusts.
SERVER_DAYS=825
CA_DAYS=3650

# Exit statuses: 1 for a failure, 2 for wrong usage, 3 when the installed
# openssl cannot make what was asked for (an ML-DSA key before OpenSSL 3.5).
die()    { printf '%s: %s\n' "$PROG" "$*" >&2; exit 1; }
misuse() { printf '%s: %s\nRun %s without arguments for the usage.\n' "$PROG" "$*" "$PROG" >&2; exit 2; }
cannot() { printf '%s: %s\n' "$PROG" "$*" >&2; exit 3; }
warn()   { printf 'Warning: %s\n' "$*" >&2; }

# Every command the script runs, looked for before the first one is.
TOOLS=(awk cat chmod cut date dirname find grep head id mkdir mktemp mv openssl rm rmdir sed tr wc)

# require COMMAND...: all of them are installed, or the script ends here and
# names each one that is not.
require() {
    local tool missing=""
    for tool in "$@"; do
        command -v "$tool" >/dev/null 2>&1 || missing+="${missing:+, }$tool"
    done
    [ -z "$missing" ] || die "not installed, or not in PATH: $missing"
}

usage() {
    cat <<EOF
Usage: $PROG COMMAND [OPTIONS]

Makes what Kula's HTTPS listener (web.tls) needs, with openssl.

Commands
  selfsigned     a key and a self-signed certificate
  ca             a certificate authority (CA) of your own: its key and certificate
  issue          a key and a certificate signed by your CA, in one step
  csr            a key and a signing request (CSR), for a CA elsewhere
  sign CSR       a certificate for a request, signed by your CA
  key            a private key alone
  check [CERT [KEY]]
                 say whether Kula serves a pair, and what browsers make of it
  types          list the key types

Options
  -n, --name NAME     a DNS name or an IP address Kula is reached by; repeat it
                      for each one (sign: default, the names the request asks for)
  -t, --type TYPE     the key type (default p384; see "$PROG types")
  -o, --out DIR       where the files are written (default: the current
                      directory; sign: the directory of the request)
  -c, --ca DIR        where the CA's files are (default: the current directory)
      --days N        days of validity (default $SERVER_DAYS; $CA_DAYS for a CA)
      --cn NAME       the common name (default: the first name; "Kula CA" for a CA)
      --permit X      ca: a domain (lan) or a network (192.0.2.0/24) the CA is
                      believed for, and for nothing else; repeat it for each one
                      (with domains alone it is believed for no address, and
                      with networks alone for no DNS name)
      --no-passphrase ca: do not protect the CA's key with a passphrase
      --reuse-key     keep the $KEY_FILE that exists, and make the rest again
  -f, --force         replace the files that exist
      --dry-run       write nothing, and print what the command would: the same
                      refusals, files and certificate (the CA's key is not
                      used, nor its passphrase asked for)
  -h, --help          this text

Files, in the directory named
  $KEY_FILE     the server's private key    (web.tls.key)
  $CERT_FILE   the server's certificate    (web.tls.cert)
  $CSR_FILE        the signing request
  $CA_KEY_FILE     the CA's private key: keep it off the hosts Kula monitors
  $CA_CERT_FILE     the CA's certificate: the file each device is told to trust

The CA's key is protected by a passphrase that openssl asks for, or takes
from the environment variable KULA_CA_PASSPHRASE when it is set.

Examples
  $PROG selfsigned -n kula.lan -n 192.0.2.10
  $PROG ca --permit lan --permit 192.0.2.0/24 -o ~/kula-ca
  $PROG issue -c ~/kula-ca -n kula1.lan -n 192.0.2.11 -o kula1
  $PROG csr -n kula.example.com -o kula           # on the Kula host
  $PROG sign kula/$CSR_FILE -c ~/kula-ca           # on the CA's machine
  $PROG check kula/$CERT_FILE kula/$KEY_FILE

Guide: docs/user/17-https.md
EOF
}

cmd_types() {
    cat <<'EOF'
TYPE      KEY          KULA                     BROWSERS
p384      ECDSA P-384  serves                   all open it (the default: recommended)
p256      ECDSA P-256  serves                   all open it
rsa3072   RSA          serves                   all open it (also rsa2048, rsa4096)
p521      ECDSA P-521  serves, with a warning   Chrome and the browsers built on it refuse it
ed25519   Ed25519      serves, with a warning   Chrome and Firefox refuse it
mldsa65   ML-DSA-65    serves, with a warning   Firefox refuses it (also mldsa44, mldsa87;
                                                post-quantum, needs OpenSSL 3.5 or later)

For a dashboard that browsers open: p384, p256 or rsa. The others are for
tools (curl, Prometheus, kula-scan). A CA's key may be any of them; a chain
signed with ed25519 or mldsa is one browsers refuse, as above.
EOF
}

# --- openssl ---------------------------------------------------------------

# quiet runs a command and shows what it printed only when it fails.
quiet() {
    if ! "$@" >"$TMP/output" 2>&1; then
        cat "$TMP/output" >&2
        return 1
    fi
}

# key_kind reads a public key (PEM) and prints what it is: p256, p384, p521,
# rsa<bits>, ed25519, mldsa<size>, or other.
key_kind() {
    local text bits
    text=$(openssl pkey -pubin -noout -text 2>/dev/null) || { echo other; return 0; }
    case $text in
        *ED25519*)    echo ed25519 ;;
        *ML-DSA-44*)  echo mldsa44 ;;
        *ML-DSA-65*)  echo mldsa65 ;;
        *ML-DSA-87*)  echo mldsa87 ;;
        *prime256v1*) echo p256 ;;
        *secp384r1*)  echo p384 ;;
        *secp521r1*)  echo p521 ;;
        *Modulus*)
            bits=$(sed -n '1s/.*(\([0-9][0-9]*\) bit.*/\1/p' <<<"$text")
            echo "rsa${bits:-0}" ;;
        *) echo other ;;
    esac
}

kind_name() {
    case $1 in
        p256) echo "ECDSA P-256" ;;
        p384) echo "ECDSA P-384" ;;
        p521) echo "ECDSA P-521" ;;
        rsa*) echo "RSA ${1#rsa} bits" ;;
        ed25519) echo "Ed25519" ;;
        mldsa*) echo "ML-DSA-${1#mldsa}" ;;
        *) echo "of a type Kula does not present" ;;
    esac
}

# refused_kind says why Kula refuses a key of this kind, or prints nothing.
refused_kind() {
    case $1 in
        rsa*)
            if [ "${1#rsa}" -lt 2048 ]; then
                echo "a ${1#rsa}-bit RSA key; 2048 bits is the least Kula presents"
            fi ;;
        other)
            echo "a key that is not RSA, ECDSA on P-256, P-384 or P-521, Ed25519 or ML-DSA, or one this openssl does not read" ;;
    esac
}

# browsers_on_key says what browsers make of a server key of this kind, or
# prints nothing when they all accept it.
browsers_on_key() {
    case $1 in
        p521) echo "Chrome and the browsers built on it do not accept an ECDSA P-521 key (ERR_SSL_VERSION_OR_CIPHER_MISMATCH); tools such as curl and Prometheus connect all the same" ;;
        ed25519) echo "Chrome (ERR_SSL_VERSION_OR_CIPHER_MISMATCH) and Firefox do not accept an Ed25519 key; tools such as curl and Prometheus connect all the same" ;;
        mldsa*) echo "Firefox does not accept an ML-DSA key yet; Chrome does, and so does a tool whose TLS library knows ML-DSA (OpenSSL 3.5, Go 1.27)" ;;
    esac
}

# browsers_on_signature says the same of a certificate signed by such a key.
browsers_on_signature() {
    case $1 in
        ed25519) echo "Chrome (ERR_CERT_INVALID) and Firefox do not verify a certificate signed with Ed25519; tools such as curl and Prometheus connect all the same" ;;
        mldsa*) echo "Firefox does not verify a certificate signed with ML-DSA yet; Chrome does, and so does a tool whose TLS library knows ML-DSA (OpenSSL 3.5, Go 1.27)" ;;
    esac
}

# digest_option prints the digest a key of this kind signs with: the one of
# its own strength, and none for the keys that bring their own.
digest_option() {
    case $1 in
        p384) echo "-sha384" ;;
        p521) echo "-sha512" ;;
        ed25519 | mldsa*) ;;
        *) echo "-sha256" ;;
    esac
}

# encrypted says whether a key file is protected by a passphrase.
encrypted() {
    grep -Eq 'BEGIN ENCRYPTED PRIVATE KEY|Proc-Type:.*ENCRYPTED' "$1"
}

# make_key TYPE FILE [protected]: a new private key. A protected one (the
# CA's) is encrypted with a passphrase.
make_key() {
    local type=$1 file=$2 protected=${3:-} args
    case $type in
        p256) args=(-algorithm EC -pkeyopt ec_paramgen_curve:P-256) ;;
        p384) args=(-algorithm EC -pkeyopt ec_paramgen_curve:P-384) ;;
        p521) args=(-algorithm EC -pkeyopt ec_paramgen_curve:P-521) ;;
        rsa2048 | rsa3072 | rsa4096) args=(-algorithm RSA -pkeyopt "rsa_keygen_bits:${type#rsa}") ;;
        ed25519) args=(-algorithm ED25519) ;;
        # Kula reads an ML-DSA key that holds the seed alone, which is not
        # what openssl writes unless told.
        mldsa44 | mldsa65 | mldsa87) args=(-algorithm "ML-DSA-${type#mldsa}" -provparam ml-dsa.output_formats=seed-only) ;;
        *) misuse "unknown key type \"$type\" (see: $PROG types)" ;;
    esac
    case $type in
        mldsa* | ed25519)
            if ! openssl genpkey "${args[@]}" -out "$TMP/probe.key" >/dev/null 2>&1; then
                case $type in
                    mldsa*) cannot "this openssl ($(openssl version | cut -d' ' -f1-2)) makes no $(kind_name "$type") key: ML-DSA needs OpenSSL 3.5 or later" ;;
                    *) cannot "this openssl ($(openssl version | cut -d' ' -f1-2)) makes no Ed25519 key" ;;
                esac
            fi
            rm -f "$TMP/probe.key" ;;
    esac
    if [ -n "$protected" ]; then
        args+=(-aes256)
        if [ -n "${KULA_CA_PASSPHRASE:-}" ]; then
            args+=(-pass env:KULA_CA_PASSPHRASE)
        else
            # openssl asks for the passphrase: let it speak.
            openssl genpkey "${args[@]}" -out "$file" || die "no key was made"
            return 0
        fi
    fi
    quiet openssl genpkey "${args[@]}" -out "$file" || die "no key was made"
}

# kind_from COMMAND...: the kind of the public key a command prints, and
# "other" when the command fails.
kind_from() {
    local public
    public=$("$@" 2>/dev/null) || { echo other; return 0; }
    key_kind <<<"$public"
}

# --- names -----------------------------------------------------------------

# san_entry NAME prints the subjectAltName entry of a DNS name or an IP
# address (DNS:kula.lan, IP:192.0.2.10), or fails for anything else. Only
# what passes here is written into an openssl configuration file.
san_entry() {
    local name=$1
    name=${name#[}
    name=${name%]}
    if [[ $name =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]]; then
        echo "IP:$name"
    elif [[ $name == *:* && $name =~ ^[0-9A-Fa-f:.]{2,45}$ ]]; then
        echo "IP:$name"
    elif [ ${#name} -le 253 ] && [[ $name =~ ^(\*\.)?[A-Za-z0-9_]([A-Za-z0-9_-]{0,61}[A-Za-z0-9_])?(\.[A-Za-z0-9_]([A-Za-z0-9_-]{0,61}[A-Za-z0-9_])?)*$ ]]; then
        echo "DNS:$name"
    else
        return 1
    fi
}

# sans sets SAN to the subjectAltName value for NAMES.
sans() {
    local name entry
    SAN=""
    for name in ${NAMES[@]+"${NAMES[@]}"}; do
        entry=$(san_entry "$name") || misuse "\"$name\" is neither a DNS name nor an IP address"
        SAN+="${SAN:+, }$entry"
    done
}

# extension NAME reads openssl's -text of a certificate or a request and
# prints the line under the extension of that name, or nothing.
extension() {
    # It reads to the end: a writer cut short would fail the pipeline.
    awk -v name="$1:" '{ sub(/^[ \t]+/, "") } index($0, name) == 1 && !found { found = 1; if ((getline line) > 0) { sub(/^[ \t]+/, "", line); print line } }'
}

# sans_in_text prints the line of the subjectAltName entries.
sans_in_text() { extension "X509v3 Subject Alternative Name"; }

# names_of_request sets NAMES to the DNS names and IP addresses a request
# asks for. The request may come from another host: its names are read as
# text and pass san_entry like those given by hand.
names_of_request() {
    local line entry
    line=$(openssl req -in "$1" -noout -text 2>/dev/null | sans_in_text)
    NAMES=()
    [ -n "$line" ] || die "the request $1 asks for no name in subjectAltName: give them with -n"
    while IFS= read -r entry; do
        entry=${entry# }
        case $entry in
            DNS:*) NAMES+=("${entry#DNS:}") ;;
            "IP Address:"*) NAMES+=("${entry#IP Address:}") ;;
            "") ;;
            *) die "the request $1 asks for \"$entry\", which this script does not sign: give the names with -n" ;;
        esac
    done < <(tr ',' '\n' <<<"$line")
    [ ${#NAMES[@]} -gt 0 ] || die "the request $1 asks for no name in subjectAltName: give them with -n"
}

# common_name DEFAULT sets COMMON_NAME to --cn, or to the default.
common_name() {
    local cn=${CN:-$1}
    cn=${cn#[}
    cn=${cn%]}
    [ -n "$CN" ] || [ ${#cn} -le 64 ] || cn=kula
    [[ $cn =~ ^[A-Za-z0-9\ ._:*-]{1,64}$ ]] || misuse "the common name \"$cn\" has more than letters, digits, spaces and . _ : * -, or over 64 characters"
    COMMON_NAME=$cn
}

mask4() {
    local bits=$1 mask=0
    [ "$bits" -eq 0 ] || mask=$(((0xffffffff << (32 - bits)) & 0xffffffff))
    printf '%d.%d.%d.%d' $((mask >> 24 & 255)) $((mask >> 16 & 255)) $((mask >> 8 & 255)) $((mask & 255))
}

mask6() {
    local bits=$1 group n out=""
    for group in 0 1 2 3 4 5 6 7; do
        n=$((bits - group * 16))
        [ "$n" -le 16 ] || n=16
        [ "$n" -ge 0 ] || n=0
        out+="${out:+:}$(printf '%x' $(((0xffff << (16 - n)) & 0xffff)))"
    done
    echo "$out"
}

# permit_entry X prints the nameConstraints entry for a domain, an address
# or a network in CIDR form, or fails.
permit_entry() {
    local what=$1 address bits entry
    if [[ $what == */* ]]; then
        address=${what%/*}
        bits=${what##*/}
        [[ $bits =~ ^[0-9]{1,3}$ ]] || return 1
        entry=$(san_entry "$address") || return 1
        case $entry in
            IP:*:*) [ "$bits" -le 128 ] && echo "permitted;$entry/$(mask6 "$bits")" ;;
            IP:*) [ "$bits" -le 32 ] && echo "permitted;$entry/$(mask4 "$bits")" ;;
            *) return 1 ;;
        esac
        return
    fi
    entry=$(san_entry "$what") || return 1
    case $entry in
        IP:*:*) echo "permitted;$entry/$(mask6 128)" ;;
        IP:*) echo "permitted;$entry/$(mask4 32)" ;;
        "DNS:*"*) return 1 ;;
        *) echo "permitted;$entry" ;;
    esac
}

# limits LIST: the nameConstraints of a CA believed for the permitted entries
# of LIST and for nothing else. A constraint binds only the kind of name it is
# of, so the kind that LIST leaves out is closed as a whole: every address, or
# every DNS name but those under "invalid", which exist nowhere.
limits() {
    local list=$1
    [[ $list == *"permitted;IP:"* ]] || list+=", excluded;IP:0.0.0.0/0.0.0.0, excluded;IP:::/::"
    [[ $list == *"permitted;DNS:"* ]] || list+=", permitted;DNS:invalid"
    echo "$list"
}

# --- files -----------------------------------------------------------------

# keep FILE...: refuse to replace a file of the staged directory without
# --force.
keep() {
    local file
    for file in "$@"; do
        if [ -e "$PLACE/${file##*/}" ] && [ -z "$FORCE" ]; then
            case $file in
                */"$KEY_FILE") die "$file exists: --reuse-key keeps it and makes the rest again, --force replaces it" ;;
                *) die "$file exists: --force replaces it" ;;
            esac
        fi
    done
}

# guarded DIR: nobody but this user and root can rename what is in DIR, or in
# a directory above it. Whoever can may swap the directory a key is being
# written in for one of their own, and read the key. The path is followed
# without symbolic links, and as it is written, for the links in it. Sets
# PLACE to the first of the two, which is the one to use from here on: a link
# may lead elsewhere the next time. Of a DIR that does not exist yet, the part
# that does is looked at.
guarded() {
    local at=$1 dir groups=(-group 0)
    # The user's own group, when it is private: it has the user's name.
    [ "$(id -gn 2>/dev/null)" != "$(id -un 2>/dev/null)" ] || groups+=(-o -group "$(id -g)")
    while [ ! -d "$at" ]; do
        [ ! -e "$at" ] && [ ! -L "$at" ] || die "$at is not a directory"
        at=$(dirname -- "$at")
    done
    [ -w "$at" ] || die "cannot write in $at"
    PLACE=$(CDPATH='' cd -P -- "$at" && pwd -P) || die "cannot enter the directory $at"
    for dir in "$PLACE" "$(CDPATH='' cd -- "$at" && pwd -L)"; do
        [ -n "$dir" ] || die "cannot enter the directory $at"
        while [ "$dir" != / ] && [ "$dir" != // ]; do
            # The owner is root or this user, and nobody else may write: not
            # others, nor a group with others in it, unless the sticky bit
            # keeps what is there to its owner (as in /tmp).
            [ -n "$(find -H "$dir" -prune \( -user 0 -o -user "$(id -u)" \) \
                \( -perm -1000 -o ! -perm -002 \( ! -perm -020 -o "${groups[@]}" \) \) 2>/dev/null)" ] ||
                die "another user can change what is in $dir, and could take a private key while it is made: choose a directory with -o that only you can write in (chmod go-w), or run this as the owner of that one"
            dir=$(dirname -- "$dir")
        done
    done
}

# stage makes the directory the files are written in before they are renamed
# into place, so that a Kula that reads the directory never sees half a file.
# A dry run writes them with the other temporary files, and leaves them there.
stage() {
    local file
    guarded "$1"
    if [ -n "$DRY_RUN" ]; then
        PLAN=$'Dry run: nothing is written. Without --dry-run, this command would\n'
        [ -d "$1" ] || PLAN+="  make      the directory $1"$'\n' PLACE=$1
    else
        [ -d "$1" ] || MADE=$1
        mkdir -p "$1" || die "cannot make the directory $1"
        # Again, now that all of it exists: in a directory like /tmp somebody
        # else may have made it first.
        guarded "$1"
    fi
    for file in "$KEY_FILE" "$CERT_FILE" "$CSR_FILE" "$CA_KEY_FILE" "$CA_CERT_FILE"; do
        # A file "renamed" to it would end up inside.
        [ ! -d "$PLACE/$file" ] || die "$1/$file is a directory"
    done
    if [ -n "$DRY_RUN" ]; then
        STAGE=$TMP/stage
        mkdir "$STAGE"
    else
        STAGE=$(mktemp -d "$PLACE/.kula-cert.XXXXXX") || die "cannot write in $1"
    fi
}

# publish DIR MODE FILE...: move staged files into place, or say so in a dry
# run. DIR is what the user calls the place. Sets RESULT to the directory they
# can be read in.
publish() {
    local dir=$1 mode=$2 file does
    shift 2
    RESULT=$PLACE
    [ -z "$DRY_RUN" ] || RESULT=$STAGE
    for file in "$@"; do
        if [ -n "$DRY_RUN" ]; then
            printf '%s' "$PLAN" # once, ahead of the first file
            PLAN=""
            does="write"
            [ ! -e "$PLACE/$file" ] || does="replace"
            printf '  %-9s %s, mode %s\n' "$does" "$dir/$file" "$mode"
            continue
        fi
        chmod "$mode" "$STAGE/$file"
        mv -f "$STAGE/$file" "$PLACE/$file"
    done
}

# server_key DIR sets KEY to the server's key and KIND to its kind: the one
# that exists with --reuse-key, else a new one, staged.
server_key() {
    local dir=$1
    NEW_KEY=""
    if [ -n "$REUSE_KEY" ]; then
        [ -f "$PLACE/$KEY_FILE" ] || die "--reuse-key: there is no $dir/$KEY_FILE"
        [ -z "$TYPE_GIVEN" ] || misuse "--reuse-key keeps the key as it is: leave out --type"
        encrypted "$PLACE/$KEY_FILE" && die "$dir/$KEY_FILE is protected by a passphrase, which Kula has no way to ask for: store it without one (openssl pkey -in <key> -out <new key>)"
        KEY=$PLACE/$KEY_FILE
    else
        keep "$dir/$KEY_FILE"
        make_key "$TYPE" "$STAGE/$KEY_FILE"
        KEY=$STAGE/$KEY_FILE
        NEW_KEY=1
    fi
    KIND=$(kind_from openssl pkey -in "$KEY" -pubout)
    local why
    why=$(refused_kind "$KIND")
    [ -z "$why" ] || die "$KEY is $why"
}

# server_config FILE: the openssl configuration of a server certificate and
# of its request: every name in subjectAltName (browsers ignore the common
# name), not a CA, for a TLS server only.
server_config() {
    local subject
    sans
    common_name "${NAMES[0]}"
    subject="CN = $COMMON_NAME"
    # For addresses alone there is no common name: OpenSSL (1.1.1 to 3.5) and
    # GnuTLS (wget on Debian) take one for a DNS name when subjectAltName has
    # none, and a CA with --permit is not believed for that name.
    [ -n "$CN" ] || [[ $SAN == *DNS:* ]] || subject="O = Kula $COMMON_NAME"
    cat >"$1" <<EOF
[req]
prompt             = no
utf8               = yes
distinguished_name = dn
x509_extensions    = server
req_extensions     = server

[dn]
$subject

[server]
subjectAltName       = $SAN
basicConstraints     = critical, CA:FALSE
keyUsage             = critical, digitalSignature
extendedKeyUsage     = serverAuth
subjectKeyIdentifier = hash
EOF
}

days() {
    local default=$1 limit=${2:-}
    local n=${DAYS:-$default}
    [[ $n =~ ^[1-9][0-9]{0,4}$ ]] || misuse "--days takes a number of days from 1 to 99999, not \"$n\""
    if [ -n "$limit" ] && [ "$n" -gt "$limit" ]; then
        warn "$n days: Apple's platforms accept $limit days at most for a certificate their user trusts"
    fi
    echo "$n"
}

need_names() {
    [ ${#NAMES[@]} -gt 0 ] || misuse "$COMMAND needs the names Kula is reached by: -n kula.lan -n 192.0.2.10"
}

# epoch DATE: a date as openssl prints it (notAfter=Dec  3 10:00:00 2026 GMT),
# in seconds since 1970. Not every system's "date" reads one.
epoch() {
    local month day h m s year before months=JanFebMarAprMayJunJulAugSepOctNovDec
    read -r _ month day h m s year _ <<<"${1//[=:]/ }"
    before=${months%%"$month"*}
    month=$((${#before} / 3 + 1))
    # Counted in years that begin in March, so that a leap day ends its year.
    if [ "$month" -gt 2 ]; then month=$((month - 3)); else month=$((month + 9)) year=$((year - 1)); fi
    echo $(((365 * year + year / 4 - year / 100 + year / 400 + (153 * month + 2) / 5 + 10#$day - 719469) * 86400 +
        10#$h * 3600 + 10#$m * 60 + 10#$s))
}

# advice prints what to do with the files that were made: nothing, after a
# dry run.
advice() { [ -n "$DRY_RUN" ] || cat; }

# headline FORMAT ARGUMENT...: the first line of the summary, which a dry run
# sets apart from the list of files.
headline() {
    [ -z "$DRY_RUN" ] || echo
    # shellcheck disable=SC2059 # the formats are those of this script
    printf "$@"
}

# fingerprint FILE: a certificate's, for the summary. The one a dry run made
# is thrown away, and the next has another.
fingerprint() {
    [ -n "$DRY_RUN" ] && [ "${1%/*}" = "$STAGE" ] ||
        printf '  SHA-256        %s\n' "$(openssl x509 -in "$1" -noout -fingerprint -sha256 | cut -d= -f2-)"
}

# describe FILE: what a certificate says, for the summary.
describe() {
    local text
    text=$(openssl x509 -in "$1" -noout -text)
    printf '  names          %s\n' "$(sans_in_text <<<"$text" | sed 's/IP Address:/IP:/g')"
    printf '  valid until    %s\n' "$(openssl x509 -in "$1" -noout -enddate | cut -d= -f2-)"
    fingerprint "$1"
}

next_steps() {
    local dir=$1
    advice <<EOF

To use it with the packaged service:
  sudo install -d -m 0750 -o root -g kula /etc/kula/tls
  sudo install -m 0640 -o root -g kula $dir/$CERT_FILE $dir/$KEY_FILE /etc/kula/tls/
and in /etc/kula/config.yaml, then restart Kula (a later replacement of the
two files needs no restart):
  web:
    tls:
      enabled: true
      cert: /etc/kula/tls/$CERT_FILE
      key: /etc/kula/tls/$KEY_FILE
EOF
}

# ca_files sets CA_CERT and CA_KEY, and CA_KIND to the kind of the CA's key.
# What signs is SIGN_CERT with SIGN_KEY, of the kind SIGN_KIND: the CA, or in
# a dry run a stand-in, the CA's certificate made over to a throwaway key.
ca_files() {
    CA_CERT=$CA_DIR/$CA_CERT_FILE
    CA_KEY=$CA_DIR/$CA_KEY_FILE
    [ -f "$CA_CERT" ] && [ -f "$CA_KEY" ] || die "no CA in $CA_DIR ($CA_CERT_FILE and $CA_KEY_FILE): make one with \"$PROG ca\", or name its directory with -c"
    quiet openssl x509 -in "$CA_CERT" -noout || die "$CA_CERT is not a certificate"
    CA_KIND=$(kind_from openssl x509 -in "$CA_CERT" -noout -pubkey)
    local why
    why=$(refused_kind "$CA_KIND")
    [ -z "$why" ] || die "the CA $CA_CERT has $why"
    SIGN_CERT=$CA_CERT SIGN_KEY=$CA_KEY SIGN_KIND=$CA_KIND
    [ -n "$DRY_RUN" ] || return 0
    SIGN_CERT=$TMP/ca.pem SIGN_KEY=$TMP/ca.key SIGN_KIND=p256
    make_key "$SIGN_KIND" "$SIGN_KEY"
    quiet openssl x509 -in "$CA_CERT" -signkey "$SIGN_KEY" -preserve_dates -sha256 -out "$SIGN_CERT" ||
        die "this openssl makes no stand-in for the CA: a dry run cannot say what it would sign"
}

# judge_request CSR: the request is one, signed with its own key, and that
# key is one Kula presents. Sets KIND to its kind. Older versions of openssl
# report a signature that does not verify without failing: its words decide.
judge_request() {
    local csr=$1 said why
    said=$(openssl req -in "$csr" -noout -verify 2>&1) || true
    grep -q 'verify OK' <<<"$said" || die "$csr is not a signing request, or was not signed with its own key"
    KIND=$(kind_from openssl req -in "$csr" -noout -pubkey)
    why=$(refused_kind "$KIND")
    [ -z "$why" ] || die "the request $csr has $why"
}

# sign_request CSR: a certificate for the request, signed by the CA, staged.
# Its names are those of NAMES, and its limits the ones written here: nothing
# is copied from the request but its subject and its key. Sets KIND to the
# kind of that key.
sign_request() {
    local csr=$1 digest passin=() n
    judge_request "$csr"
    n=$(days "$SERVER_DAYS" "$SERVER_DAYS")
    sans

    cat >"$TMP/sign.ext" <<EOF
subjectAltName         = $SAN
basicConstraints       = critical, CA:FALSE
keyUsage               = critical, digitalSignature
extendedKeyUsage       = serverAuth
subjectKeyIdentifier   = hash
authorityKeyIdentifier = keyid
EOF
    digest=$(digest_option "$SIGN_KIND")
    # A random serial number, positive, of 16 bytes: no file to keep beside the CA.
    local args=(-req -in "$csr" -CA "$SIGN_CERT" -CAkey "$SIGN_KEY" -set_serial "0x1$(openssl rand -hex 16 | cut -c2-)"
        -days "$n" -extfile "$TMP/sign.ext" -out "$STAGE/$CERT_FILE")
    [ -z "$digest" ] || args+=("$digest")
    if encrypted "$SIGN_KEY" && [ -z "${KULA_CA_PASSPHRASE:-}" ]; then
        # openssl asks for the CA's passphrase: let it speak.
        openssl x509 "${args[@]}" || die "the CA did not sign"
    else
        ! encrypted "$SIGN_KEY" || passin=(-passin env:KULA_CA_PASSPHRASE)
        quiet openssl x509 "${args[@]}" ${passin[@]+"${passin[@]}"} || die "the CA did not sign"
    fi
    # What the CA is not believed for (its nameConstraints) no client accepts.
    if ! quiet openssl verify -CAfile "$SIGN_CERT" "$STAGE/$CERT_FILE"; then
        ! grep -q 'subtree violation' "$TMP/output" ||
            die "the CA $CA_CERT is not believed for all of $SAN, so no client accepts the certificate: --permit limited the CA when it was made, and a DNS name needs a domain there, an address a network (without a DNS name, the common name of a request counts as one)"
        die "the certificate does not verify against $CA_CERT"
    fi
}

signed_summary() {
    local dir=$1 concern
    headline 'A certificate signed by %s, in %s:\n' "$(openssl x509 -in "$CA_CERT" -noout -subject -nameopt RFC2253 | cut -d= -f2-)" "$dir"
    printf '  %-15s%s\n' "$CERT_FILE" "the certificate, for an $(kind_name "$KIND") key"
    describe "$RESULT/$CERT_FILE"
    concern=$(browsers_on_key "$KIND")
    [ -n "$concern" ] || concern=$(browsers_on_signature "$CA_KIND")
    [ -z "$concern" ] || warn "Kula serves it, but $concern."
}

# --- commands --------------------------------------------------------------

cmd_key() {
    stage "$OUT"
    server_key "$OUT"
    [ -n "$NEW_KEY" ] || die "--reuse-key leaves nothing for \"key\" to do"
    publish "$OUT" 0600 "$KEY_FILE"
    headline 'An %s key: %s\n' "$(kind_name "$KIND")" "$OUT/$KEY_FILE"
    local concern
    concern=$(browsers_on_key "$KIND")
    [ -z "$concern" ] || warn "Kula serves a certificate for it, but $concern."
}

cmd_selfsigned() {
    need_names
    stage "$OUT"
    [ -n "$REUSE_KEY" ] || keep "$OUT/$CERT_FILE"
    server_key "$OUT"
    server_config "$TMP/server.cnf"
    local digest n args
    n=$(days "$SERVER_DAYS" "$SERVER_DAYS")
    digest=$(digest_option "$KIND")
    args=(-new -x509 -config "$TMP/server.cnf" -key "$KEY" -days "$n" -out "$STAGE/$CERT_FILE")
    [ -z "$digest" ] || args+=("$digest")
    quiet openssl req "${args[@]}" || die "no certificate was made"
    [ -z "$NEW_KEY" ] || publish "$OUT" 0600 "$KEY_FILE"
    publish "$OUT" 0644 "$CERT_FILE"

    headline 'A self-signed certificate, in %s:\n' "$OUT"
    printf '  %-15s%s\n' "$KEY_FILE" "the private key, $(kind_name "$KIND")$([ -n "$NEW_KEY" ] || echo ", kept")"
    printf '  %-15s%s\n' "$CERT_FILE" "the certificate"
    describe "$RESULT/$CERT_FILE"
    local concern
    concern=$(browsers_on_key "$KIND")
    [ -z "$concern" ] || warn "Kula serves it, but $concern."
    advice <<EOF

A browser warns of it until the device is told to trust it: compare the
SHA-256 fingerprint above with the one the browser shows.
EOF
    next_steps "$OUT"
}

cmd_ca() {
    [ ${#NAMES[@]} -eq 0 ] || misuse "a CA is not made for a name: limit it with --permit"
    local dir=${CA_DIR_GIVEN:-$OUT} entry permitted="" believed="every name (no --permit)" what n digest kind args passin=()
    local protected=$PASSPHRASE # a dry run throws the key away, and asks for nothing
    [ -z "$DRY_RUN" ] || protected=""
    for what in ${PERMIT[@]+"${PERMIT[@]}"}; do
        entry=$(permit_entry "$what") || misuse "--permit takes a domain (lan, example.com), an address or a network (192.0.2.0/24), not \"$what\""
        permitted+="${permitted:+, }$entry"
    done
    if [ -n "$permitted" ]; then
        believed=$(printf '%s, ' "${PERMIT[@]}")
        believed=${believed%, }
        [[ $permitted == *IP:* ]] || believed+=", and no address"
        [[ $permitted == *DNS:* ]] || believed+=", and no DNS name"
    fi
    common_name "Kula CA"
    stage "$dir"
    keep "$dir/$CA_KEY_FILE" "$dir/$CA_CERT_FILE"
    if [ -n "$protected" ] && [ -z "${KULA_CA_PASSPHRASE:-}" ]; then
        echo "openssl asks for the passphrase of the CA's key: twice for the new key, and once more to sign the CA's certificate with it." >&2
    fi
    make_key "$TYPE" "$STAGE/$CA_KEY_FILE" "$protected"

    # pathlen:0: it signs server certificates and no further CA.
    cat >"$TMP/ca.cnf" <<EOF
[req]
prompt             = no
utf8               = yes
distinguished_name = dn
x509_extensions    = ca

[dn]
CN = $COMMON_NAME

[ca]
basicConstraints     = critical, CA:TRUE, pathlen:0
keyUsage             = critical, keyCertSign, cRLSign
subjectKeyIdentifier = hash
EOF
    [ -z "$permitted" ] || echo "nameConstraints      = critical, $(limits "$permitted")" >>"$TMP/ca.cnf"

    n=$(days "$CA_DAYS")
    if [ -n "$protected" ]; then
        if [ -n "${KULA_CA_PASSPHRASE:-}" ]; then
            passin=(-passin env:KULA_CA_PASSPHRASE)
            kind=$(kind_from openssl pkey -in "$STAGE/$CA_KEY_FILE" "${passin[@]}" -pubout)
        else
            # The key just made is read twice, for its kind and to sign:
            # openssl asks for the passphrase each time.
            kind=$TYPE
        fi
    else
        kind=$(kind_from openssl pkey -in "$STAGE/$CA_KEY_FILE" -pubout)
    fi
    digest=$(digest_option "$kind")
    args=(-new -x509 -config "$TMP/ca.cnf" -key "$STAGE/$CA_KEY_FILE" -days "$n" -out "$STAGE/$CA_CERT_FILE")
    [ -z "$digest" ] || args+=("$digest")
    if [ -n "$protected" ] && [ -z "${KULA_CA_PASSPHRASE:-}" ]; then
        openssl req "${args[@]}" || die "no CA certificate was made"
    else
        quiet openssl req "${args[@]}" ${passin[@]+"${passin[@]}"} || die "no CA certificate was made"
    fi
    publish "$dir" 0600 "$CA_KEY_FILE"
    publish "$dir" 0644 "$CA_CERT_FILE"

    headline 'A certificate authority, in %s:\n' "$dir"
    printf '  %-15s%s\n' "$CA_KEY_FILE" "its private key, $(kind_name "$kind")$([ -n "$PASSPHRASE" ] && echo ", protected by the passphrase" || echo ", NOT protected by a passphrase")"
    printf '  %-15s%s\n' "$CA_CERT_FILE" "its certificate"
    printf '  believed for   %s\n' "$believed"
    printf '  valid until    %s\n' "$(openssl x509 -in "$RESULT/$CA_CERT_FILE" -noout -enddate | cut -d= -f2-)"
    fingerprint "$RESULT/$CA_CERT_FILE"
    local concern
    concern=$(browsers_on_signature "$kind")
    [ -z "$concern" ] || warn "Kula serves what this CA signs, but $concern."
    [ -n "$permitted" ] || warn "without --permit this CA is believed for every site: guard its key all the more."
    advice <<EOF

Keep $CA_KEY_FILE in this one place, never on a host Kula monitors: whoever
holds it makes certificates that your devices believe. Only $CA_CERT_FILE goes
to the devices, each of which is told once to trust it ("Your own
certificate authority" in docs/user/17-https.md). Then, for each Kula:
  $PROG issue -c $dir -n <name> -n <address> -o <directory>
EOF
}

cmd_csr() {
    need_names
    stage "$OUT"
    [ -n "$REUSE_KEY" ] || keep "$OUT/$CSR_FILE"
    server_key "$OUT"
    make_request
    [ -z "$NEW_KEY" ] || publish "$OUT" 0600 "$KEY_FILE"
    publish "$OUT" 0644 "$CSR_FILE"

    headline 'A signing request, in %s:\n' "$OUT"
    printf '  %-15s%s\n' "$KEY_FILE" "the private key, $(kind_name "$KIND")$([ -n "$NEW_KEY" ] || echo ", kept")"
    printf '  %-15s%s\n' "$CSR_FILE" "the request, for $SAN"
    local concern
    concern=$(browsers_on_key "$KIND")
    [ -z "$concern" ] || warn "Kula serves a certificate for this key, but $concern."
    advice <<EOF

Send $CSR_FILE to the CA, and nothing else: $KEY_FILE never leaves this host.
With a CA made by this script, on the machine that keeps it:
  $PROG sign $CSR_FILE -c <the CA's directory>
With another CA, put what comes back in $CERT_FILE, the server's certificate
first and then the intermediates, without the root, and check the pair:
  $PROG check $OUT/$CERT_FILE $OUT/$KEY_FILE
EOF
}

# make_request: the request for KEY and NAMES, staged.
make_request() {
    local digest args
    server_config "$TMP/server.cnf"
    digest=$(digest_option "$KIND")
    args=(-new -config "$TMP/server.cnf" -key "$KEY" -out "$STAGE/$CSR_FILE")
    [ -z "$digest" ] || args+=("$digest")
    quiet openssl req "${args[@]}" || die "no request was made"
}

cmd_sign() {
    [ ${#ARGS[@]} -eq 1 ] || misuse "sign takes one request: $PROG sign $CSR_FILE"
    local csr=${ARGS[0]} dir
    [ -f "$csr" ] || die "there is no request $csr"
    dir=${OUT_GIVEN:-$(dirname "$csr")}
    ca_files
    judge_request "$csr"
    [ ${#NAMES[@]} -gt 0 ] || names_of_request "$csr"
    stage "$dir"
    keep "$dir/$CERT_FILE"
    sign_request "$csr"
    publish "$dir" 0644 "$CERT_FILE"
    signed_summary "$dir"
    advice <<EOF

It goes back to the Kula host, beside the key the request was made with:
$PROG check <directory> there says whether the two belong together.
EOF
}

cmd_issue() {
    need_names
    ca_files
    stage "$OUT"
    [ -n "$REUSE_KEY" ] || keep "$OUT/$CERT_FILE" "$OUT/$CSR_FILE"
    server_key "$OUT"
    make_request
    sign_request "$STAGE/$CSR_FILE"
    [ -z "$NEW_KEY" ] || publish "$OUT" 0600 "$KEY_FILE"
    publish "$OUT" 0644 "$CSR_FILE" "$CERT_FILE"
    signed_summary "$OUT"
    printf '  %-15s%s\n' "$KEY_FILE" "the private key$([ -n "$NEW_KEY" ] || echo ", kept")"
    printf '  %-15s%s\n' "$CSR_FILE" "the request: \"$PROG sign\" makes the next certificate from it"
    next_steps "$OUT"
}

# split_chain FILE: the certificates of a PEM file, each in $TMP/chain.<n>,
# and their number in CHAIN.
split_chain() {
    rm -f "$TMP"/chain.*
    CHAIN=$(awk -v prefix="$TMP/chain." '
        /-----BEGIN CERTIFICATE-----/ { n++; inside = 1 }
        inside { print > (prefix n) }
        /-----END CERTIFICATE-----/ { inside = 0; close(prefix n) }
        END { print n + 0 }' "$1")
}

# issued CERT ISSUER: whether the second certificate signed the first: not one
# of another name, key or serial number, which versions of openssl tell apart
# by different errors. What else it has to say of the two is not asked here.
issued() {
    local said
    said=$(openssl verify -partial_chain -no_check_time -trusted "$2" "$1" 2>&1) || true
    ! grep -Eq '^error (2|7|20|29|30|31) ' <<<"$said"
}

# judge_use TEXT KEY: what a client refuses in the use the server's
# certificate is for, read in its -text, and who can read the key. Kula
# presents it all the same.
judge_use() {
    local text=$1 key=$2 use
    [[ $(sans_in_text <<<"$text") =~ (DNS|IP\ Address): ]] ||
        hm "the certificate names no host in subjectAltName, and browsers ignore the common name."
    use=$(extension "X509v3 Extended Key Usage" <<<"$text")
    [ -z "$use" ] || [[ $use == *"TLS Web Server Authentication"* ]] ||
        hm "the certificate is not one for a server, and every client refuses it: extendedKeyUsage has no serverAuth ($use)."
    use=$(extension "X509v3 Key Usage" <<<"$text")
    [ -z "$use" ] || [[ $use == *"Digital Signature"* ]] ||
        hm "the certificate does not let its key sign, as TLS 1.3 has it do, and Chrome refuses it (ERR_SSL_KEY_USAGE_INCOMPATIBLE): keyUsage has no digitalSignature ($use)."
    [[ $(extension "TLS Feature" <<<"$text") != *status_request* ]] ||
        hm "the certificate demands a stapled OCSP answer (must-staple), which Kula does not send, and Firefox refuses it (MOZILLA_PKIX_ERROR_REQUIRED_TLS_FEATURE_MISSING)."
    [[ $(extension "X509v3 Basic Constraints" <<<"$text") != *CA:TRUE* ]] ||
        hm "the certificate is a CA's: a device that is told to trust it believes every certificate this key signs, for any site, and Firefox refuses it (MOZILLA_PKIX_ERROR_CA_CERT_USED_AS_END_ENTITY). Make one that is not (CA:FALSE), as \"$PROG selfsigned\" does."
    [ -z "$(find -L "$key" -prune -perm -004)" ] ||
        hm "the mode of $key lets every user of this host read the key: chmod o= $key"
}

# judge_dates FILE: whether the certificate is valid now, and for how long. It
# is time to renew it when a fifth of its life is left, and 14 days at most.
judge_dates() {
    local from until now left
    from=$(openssl x509 -in "$1" -noout -startdate)
    until=$(openssl x509 -in "$1" -noout -enddate)
    now=$(date +%s)
    left=$((($(epoch "$until") - $(epoch "$from")) / 5))
    [ "$left" -le 1209600 ] || left=1209600
    if [ "$now" -lt "$(epoch "$from")" ]; then
        hm "the certificate is not valid until ${from#*=}: Kula presents it, and every client refuses it."
    elif [ "$now" -ge "$(epoch "$until")" ]; then
        hm "the certificate has ended: Kula presents it, and every client refuses it."
    elif [ $(($(epoch "$until") - now)) -lt "$left" ]; then
        hm "the certificate ends soon, on ${until#*=}: renew it."
    fi
}

# judge_issuer CERT TEXT: whether the file holds the certificate that issued
# the server's, unless this host's own store leads to it. A server's
# certificate alone is what a root may well have issued: only one that says
# where its issuer is found, as those of public CAs do, is warned of.
judge_issuer() {
    local cert=$1 text=$2 issuer url i
    issuer=$(openssl x509 -in "$TMP/chain.1" -noout -issuer -nameopt RFC2253)
    issuer=${issuer#issuer=}
    for ((i = 2; i <= CHAIN; i++)); do
        ! issued "$TMP/chain.1" "$TMP/chain.$i" || return 0
    done
    ! openssl verify -untrusted "$cert" "$TMP/chain.1" >/dev/null 2>&1 || return 0
    if [ "$CHAIN" -gt 1 ]; then
        hm "no other certificate in $cert issued the server's: a client that does not have $issuer refuses it. Put that one after the server's certificate."
        return 0
    fi
    url=$(sed -n '/^ *CA Issuers - URI:/{s///p;q;}' <<<"$text")
    [ -z "$url" ] ||
        hm "$cert holds the server's certificate alone: a client that does not have $issuer refuses it. Unless that is a root your devices trust, put it after the server's certificate, as in a CA's fullchain.pem (it is at $url)."
}

cmd_check() {
    [ ${#ARGS[@]} -le 2 ] || misuse "check takes a certificate and a key: $PROG check $CERT_FILE $KEY_FILE"
    local dir=${ARGS[0]:-$OUT} cert key
    if [ -d "$dir" ]; then
        cert=$dir/$CERT_FILE
        key=${ARGS[1]:-$dir/$KEY_FILE}
    else
        cert=$dir
        key=${ARGS[1]:-$(dirname "$cert")/$KEY_FILE}
    fi
    local refused=0 warned=0 i kind why concern signature subject issuer text file leaf="" own=""
    no() { printf 'Refused: %s\n' "$*"; refused=1; }
    hm() { printf 'Warning: %s\n' "$*"; warned=1; }

    [ -f "$cert" ] || die "there is no certificate $cert"
    [ -f "$key" ] || die "there is no key $key"
    for file in "$cert" "$key"; do
        [ "$(wc -c <"$file")" -le 1048576 ] || no "$file is over 1 MiB, the most Kula reads"
    done
    split_chain "$cert"
    [ "$CHAIN" -gt 0 ] || die "$cert holds no PEM certificate"
    quiet openssl x509 -in "$TMP/chain.1" -noout || die "the first certificate of $cert does not parse"

    printf '%s, with %s:\n' "$cert" "$key"
    describe "$TMP/chain.1"

    if encrypted "$key"; then
        no "the key is protected by a passphrase, which Kula has no way to ask for: store it without one (openssl pkey -in <key> -out <new key>)"
    elif ! openssl pkey -in "$key" -noout 2>/dev/null; then
        no "the key does not parse"
    elif [ "$(openssl pkey -in "$key" -pubout 2>/dev/null | openssl sha256)" != "$(openssl x509 -in "$TMP/chain.1" -noout -pubkey | openssl sha256)" ]; then
        no "the key is not the one the certificate is for"
    fi

    for ((i = 1; i <= CHAIN; i++)); do
        file=$TMP/chain.$i
        text=$(openssl x509 -in "$file" -noout -text 2>/dev/null) || { no "certificate $i of $cert does not parse"; continue; }
        subject=$(openssl x509 -in "$file" -noout -subject -nameopt RFC2253)
        issuer=$(openssl x509 -in "$file" -noout -issuer -nameopt RFC2253)
        # A self-signed root sent along is not judged: clients use their own copy.
        if [ "$i" -gt 1 ] && [ "${subject#subject=}" = "${issuer#issuer=}" ]; then
            continue
        fi
        local which="the certificate"
        [ "$i" -eq 1 ] || which="the intermediate ${subject#subject=}"
        kind=$(kind_from openssl x509 -in "$file" -noout -pubkey)
        why=$(refused_kind "$kind")
        [ -z "$why" ] || no "$which has $why"
        signature=$(sed -n '/^ *Signature Algorithm: */{s///p;q;}' <<<"$text")
        case $(printf '%s' "$signature" | tr '[:upper:]' '[:lower:]') in
            *md2* | *md5* | *sha1*) no "$which is signed with $signature; SHA-256 is the least Kula presents" ;;
            *ed25519*) hm "$which: $(browsers_on_signature ed25519)." ;;
            *ml-dsa*) hm "$which: $(browsers_on_signature mldsa)." ;;
        esac
        if [ "$i" -eq 1 ]; then
            printf '  key            %s\n' "$(kind_name "$kind")"
            printf '  signed with    %s, by %s\n' "$signature" "${issuer#issuer=}"
            concern=$(browsers_on_key "$kind")
            [ -z "$concern" ] || hm "$concern."
            judge_use "$text" "$key"
            judge_dates "$file"
            leaf=$text
            [ "${subject#subject=}" != "${issuer#issuer=}" ] || own=1
        fi
    done

    # With a CA of this script at hand, the chain is followed to it.
    if [ -n "$CA_DIR_GIVEN" ] || [ -f "$CA_DIR/$CA_CERT_FILE" ]; then
        [ -f "$CA_DIR/$CA_CERT_FILE" ] || die "there is no $CA_DIR/$CA_CERT_FILE"
        if openssl verify -CAfile "$CA_DIR/$CA_CERT_FILE" -untrusted "$cert" "$TMP/chain.1" >"$TMP/output" 2>&1; then
            printf '  chain          leads to %s\n' "$CA_DIR/$CA_CERT_FILE"
        else
            hm "the chain does not lead to $CA_DIR/$CA_CERT_FILE: $(grep -m 1 '^error' "$TMP/output" || head -n 1 "$TMP/output")"
        fi
    elif [ -z "$own" ]; then
        judge_issuer "$cert" "$leaf"
    fi

    if [ "$refused" -ne 0 ]; then
        echo "Kula does not start with this pair."
        exit 1
    fi
    if [ "$warned" -ne 0 ]; then
        echo "Kula serves this pair, with the warnings above."
    else
        echo "Kula serves this pair, and nothing was found that a browser refuses, if it trusts the issuer."
    fi
}

# --- main ------------------------------------------------------------------

require cat # all that the usage and the key types take
[ $# -gt 0 ] || { usage; exit 2; }
COMMAND=$1
shift

NAMES=()
PERMIT=()
ARGS=()
TYPE=p384
TYPE_GIVEN=""
OUT=.
OUT_GIVEN=""
CA_DIR=.
CA_DIR_GIVEN=""
DAYS=""
CN=""
PASSPHRASE=1
REUSE_KEY=""
FORCE=""
DRY_RUN=""

value() { [ $# -ge 2 ] || misuse "$1 needs a value"; }
while [ $# -gt 0 ]; do
    case $1 in
        -n | --name) value "$@"; NAMES+=("$2"); shift 2 ;;
        -t | --type) value "$@"; TYPE=$2; TYPE_GIVEN=1; shift 2 ;;
        -o | --out) value "$@"; OUT=${2%/}; OUT=${OUT:-/}; OUT_GIVEN=$OUT; shift 2 ;;
        -c | --ca) value "$@"; CA_DIR=${2%/}; CA_DIR=${CA_DIR:-/}; CA_DIR_GIVEN=$CA_DIR; shift 2 ;;
        --days) value "$@"; DAYS=$2; shift 2 ;;
        --cn) value "$@"; CN=$2; shift 2 ;;
        --permit) value "$@"; PERMIT+=("$2"); shift 2 ;;
        --no-passphrase) PASSPHRASE=""; shift ;;
        --reuse-key) REUSE_KEY=1; shift ;;
        -f | --force) FORCE=1; shift ;;
        --dry-run) DRY_RUN=1; shift ;;
        -h | --help) usage; exit 0 ;;
        --) shift; ARGS+=("$@"); break ;;
        -*) misuse "unknown option $1" ;;
        *) ARGS+=("$1"); shift ;;
    esac
done
[ "$TYPE" != rsa ] || TYPE=rsa3072

case $COMMAND in
    -h | --help | help) usage; exit 0 ;;
    types) cmd_types; exit 0 ;;
    key | selfsigned | ca | csr | issue | sign | check) ;;
    *) misuse "unknown command \"$COMMAND\"" ;;
esac
case $COMMAND in
    sign | check) ;;
    *) [ ${#ARGS[@]} -eq 0 ] || misuse "$COMMAND takes no \"${ARGS[0]}\": names are given with -n" ;;
esac
[ "$COMMAND" = ca ] || [ ${#PERMIT[@]} -eq 0 ] || misuse "--permit limits a CA: it belongs to \"$PROG ca\""
[ -z "$REUSE_KEY" ] || [ -z "$FORCE" ] || misuse "--reuse-key keeps the key and --force replaces it: give one of them"

require "${TOOLS[@]}"

TMP=$(mktemp -d)
STAGE=""
PLACE=""
MADE="" # the directory this run made: removed again when nothing was written in it
trap 'rm -rf "$TMP" ${STAGE:+"$STAGE"}; [ -z "$MADE" ] || rmdir "$MADE" 2>/dev/null || true' EXIT

"cmd_$COMMAND"
