#!/bin/sh
# One-shot initialiser of the LAB S3 target, Versity S3 Gateway (compose profile "lab",
# ADR 0049). Idempotent: run it again and it converges. It creates:
#
#   users    $LAB_GATEWAY_ACCESS_KEY and $LAB_ADMIN_ACCESS_KEY
#   bucket   $BUCKET, with VERSIONING ENABLED (see below)
#   policy   one bucket policy that gives each user its rights:
#     gateway  get, put and list under $PREFIX, and delete ONLY under
#              $PREFIX/<device>/locks/ (restic removes its own lock files; engine 3.4). It
#              holds none of s3:DeleteObjectVersion, s3:PutLifecycleConfiguration,
#              s3:PutBucketVersioning or s3:BypassGovernanceRetention.
#              (s3:GetBucketLocation sits in its own statement: the s3:prefix condition is
#              valid for s3:ListBucket only.)
#     admin    every s3 action on the bucket (the maintenance worker: forget, prune,
#              overwrite)
#
# Storage-layer protection is versioning, not the gateway's flags. rclone's --append-only
# is an application-layer guard: the gateway key's s3:PutObject can overwrite an object if
# the gateway host is compromised. With versioning on, an overwrite or a delete marker only
# adds a version, and the gateway cannot remove a version (no s3:DeleteObjectVersion), turn
# versioning off or shorten a lifecycle rule. So a compromised gateway can write garbage
# and hide the current object, but the prior versions survive and are recoverable with the
# admin credential. Bucket versioning is REQUIRED in production too (deploy/compose/README.md).
# This is not immutability: Object Lock governance is M9 (L-GOV-1). Only the admin credential
# may hold lifecycle and version-delete rights.
#
# Production does not run this: you scope the provider keys yourself, and the policy below is
# the template. At a provider with per-user policies (AWS, Wasabi), give each user its own
# statements and leave out "Principal".
#
# No secret is placed on a command line, with ONE exception that versitygw forces: creating or
# updating a user takes --secret, so the two LAB user secrets are in the argv of that
# short-lived process, inside this single-purpose container. They are throw-away lab values;
# do not reuse them anywhere.

set -eu

for v in LAB_ROOT_ACCESS_KEY LAB_ROOT_SECRET_KEY BUCKET LAB_GATEWAY_ACCESS_KEY LAB_GATEWAY_SECRET_KEY \
         LAB_ADMIN_ACCESS_KEY LAB_ADMIN_SECRET_KEY; do
  eval "val=\${$v:-}"
  if [ -z "$val" ]; then
    echo "s3-init: $v is not set" >&2
    exit 1
  fi
done
PREFIX="${PREFIX:-}"
PREFIX="${PREFIX#/}"
PREFIX="${PREFIX%/}"

SERVER="${LAB_S3_SERVER:-http://s3:9000}"
REGION=us-east-1
umask 077
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# s3 METHOD PATH [BODYFILE]: one signed request as the root user. Prints the HTTP status; the
# answer is in $TMP/answer. The credentials reach curl on stdin (--config -).
s3() {
  printf 'user = "%s:%s"\n' "$LAB_ROOT_ACCESS_KEY" "$LAB_ROOT_SECRET_KEY" \
    | curl --config - -sS --max-time 20 --aws-sigv4 "aws:amz:$REGION:s3" -X "$1" \
        ${3:+--data-binary "@$3"} -H 'Content-Type:' -o "$TMP/answer" -w '%{http_code}' "$SERVER$2"
}

# must WHAT METHOD PATH [BODYFILE]: the same, and stop unless the answer is 2xx.
must() {
  what="$1"
  shift
  status="$(s3 "$@")"
  case "$status" in
    2??) ;;
    *)
      echo "s3-init: $what failed: HTTP $status" >&2
      cat "$TMP/answer" >&2
      exit 1
      ;;
  esac
}

echo "s3-init: waiting for the server"
i=0
until status="$(s3 GET / 2>/dev/null)"; [ "$status" = 200 ]; do
  i=$((i + 1))
  if [ "$i" -ge 30 ]; then
    echo "s3-init: no usable answer from $SERVER (HTTP $status; 000: no connection, 403: wrong root credentials)" >&2
    exit 1
  fi
  sleep 2
done

# The root credentials reach versitygw admin through its environment.
export ADMIN_ACCESS_KEY="$LAB_ROOT_ACCESS_KEY" ADMIN_SECRET_KEY="$LAB_ROOT_SECRET_KEY"
export ADMIN_ENDPOINT_URL="$SERVER" ADMIN_REGION="$REGION"

# user ACCESS SECRET: create it, or set its secret again when it exists already.
user() {
  versitygw admin create-user --access "$1" --secret "$2" --role user >/dev/null 2>&1 \
    || versitygw admin update-user --access "$1" --secret "$2" --role user >/dev/null
}
echo "s3-init: users"
user "$LAB_GATEWAY_ACCESS_KEY" "$LAB_GATEWAY_SECRET_KEY"
user "$LAB_ADMIN_ACCESS_KEY" "$LAB_ADMIN_SECRET_KEY"

echo "s3-init: bucket $BUCKET"
if [ "$(s3 GET "/$BUCKET?location=")" != 200 ]; then
  must "creating the bucket" PUT "/$BUCKET"
fi

# Versioning is what makes an overwrite by the gateway key recoverable. Fail loudly if it
# cannot be enabled: a lab that silently lacks it would test something production forbids.
echo "s3-init: versioning on $BUCKET"
cat > "$TMP/versioning.xml" <<EOF
<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status></VersioningConfiguration>
EOF
must "enabling versioning" PUT "/$BUCKET?versioning=" "$TMP/versioning.xml"
must "reading the versioning state" GET "/$BUCKET?versioning="
if ! grep -q '<Status>Enabled</Status>' "$TMP/answer"; then
  echo "s3-init: versioning is not enabled on $BUCKET" >&2
  exit 1
fi

if [ -n "$PREFIX" ]; then
  # Both the objects under the prefix AND the bare prefix key (FIX16, lab run): rclone probes
  # whether its remote root is a file with a HEAD on "<prefix>"; a 403 there makes it treat
  # the prefix as a file and serve from the BUCKET ROOT, after which every object access is
  # outside the prefix (403 -> gateway 500). A 404 keeps the root on the prefix. No object is
  # ever stored at the bare key, so the grant is inert.
  OBJECTS="arn:aws:s3:::$BUCKET/$PREFIX\", \"arn:aws:s3:::$BUCKET/$PREFIX/*"
  LOCKS="arn:aws:s3:::$BUCKET/$PREFIX/*/locks/*"
  LISTPFX="\"$PREFIX\", \"$PREFIX/*\""
else
  OBJECTS="arn:aws:s3:::$BUCKET/*"
  LOCKS="arn:aws:s3:::$BUCKET/*/locks/*"
  LISTPFX="\"*\""
fi

cat > "$TMP/policy.json" <<EOF
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "GatewayLocation",
      "Effect": "Allow",
      "Principal": {"AWS": ["$LAB_GATEWAY_ACCESS_KEY"]},
      "Action": ["s3:GetBucketLocation"],
      "Resource": ["arn:aws:s3:::$BUCKET"]
    },
    {
      "Sid": "GatewayList",
      "Effect": "Allow",
      "Principal": {"AWS": ["$LAB_GATEWAY_ACCESS_KEY"]},
      "Action": ["s3:ListBucket"],
      "Resource": ["arn:aws:s3:::$BUCKET"],
      "Condition": {"StringLike": {"s3:prefix": [$LISTPFX]}}
    },
    {
      "Sid": "GatewayObjects",
      "Effect": "Allow",
      "Principal": {"AWS": ["$LAB_GATEWAY_ACCESS_KEY"]},
      "Action": ["s3:GetObject", "s3:PutObject"],
      "Resource": ["$OBJECTS"]
    },
    {
      "Sid": "GatewayLocks",
      "Effect": "Allow",
      "Principal": {"AWS": ["$LAB_GATEWAY_ACCESS_KEY"]},
      "Action": ["s3:DeleteObject"],
      "Resource": ["$LOCKS"]
    },
    {
      "Sid": "Admin",
      "Effect": "Allow",
      "Principal": {"AWS": ["$LAB_ADMIN_ACCESS_KEY"]},
      "Action": ["s3:*"],
      "Resource": ["arn:aws:s3:::$BUCKET", "arn:aws:s3:::$BUCKET/*"]
    }
  ]
}
EOF
echo "s3-init: policy"
must "setting the bucket policy" PUT "/$BUCKET?policy=" "$TMP/policy.json"

# Lifecycle: Versity S3 Gateway has no lifecycle rules, so lab versions accumulate. In
# production, expire NON-CURRENT versions only after N days, applied with the ADMIN credential,
# never the gateway's. Pick N larger than the window in which you would notice tampering and
# than your provider's minimum storage duration. The current version must never expire:
#
#   aws s3api put-bucket-lifecycle-configuration --bucket <bucket> --lifecycle-configuration \
#     '{"Rules":[{"ID":"old-versions","Status":"Enabled","Filter":{"Prefix":""},"NoncurrentVersionExpiration":{"NoncurrentDays":30}}]}'
#
# (This call replaces every rule the bucket has: read them first.)

echo "s3-init: done (bucket $BUCKET, prefix '${PREFIX}', users $LAB_GATEWAY_ACCESS_KEY and $LAB_ADMIN_ACCESS_KEY)"
