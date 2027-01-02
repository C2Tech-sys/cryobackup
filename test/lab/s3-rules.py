#!/usr/bin/env python3
"""Check the lab S3 target against the storage rules CryoBackup relies on.

usage: s3-rules.py <.env file> [--again] [--engine]

Talks to the running lab profile (s3 up, s3-init done) as the two users s3-init creates:
the gateway user must be able to add backups and remove its own lock files and nothing more;
the admin user must be able to get overwritten data back. The names and keys come from the
.env file; the endpoint is LAB_S3_ENDPOINT, or LAB_S3_BIND:LAB_S3_PORT of that file.

--again    also require data of an earlier run: proof that it survived a restart
--engine   also run restic through `rclone serve restic --append-only` (both on the PATH)

Every run writes under its own device name and leaves it there. Lab only: never point this at
a bucket you care about. Python 3 standard library; no key is printed or put on a command line.
"""
import base64, datetime, hashlib, hmac, os, re, secrets, shutil, socket, subprocess, sys, tempfile, time
import urllib.error, urllib.parse, urllib.request

args = [a for a in sys.argv[1:] if not a.startswith("--")]
flags = {a for a in sys.argv[1:] if a.startswith("--")}
if len(args) != 1 or flags - {"--again", "--engine"}:
    sys.exit(__doc__)
with open(args[0], encoding="utf-8") as f:
    ENV = dict(m.groups() for m in re.finditer(r"(?m)^([A-Z][A-Z0-9_]*)=(.*?)\s*$", f.read()))
BUCKET, PREFIX, REGION = ENV["BUCKET"], ENV["PREFIX"].strip("/"), "us-east-1"
URL = os.environ.get("LAB_S3_ENDPOINT") or f"http://{ENV['LAB_S3_BIND']}:{ENV['LAB_S3_PORT']}"
KEYS = {w: (ENV[f"LAB_{w.upper()}_ACCESS_KEY"], ENV[f"LAB_{w.upper()}_SECRET_KEY"]) for w in ("gateway", "admin")}
if not PREFIX:
    sys.exit("PREFIX is empty: the prefix rules cannot be checked")
RUN = "rules-" + secrets.token_hex(4)
results = []


def check(name, ok, detail=""):
    results.append(bool(ok))
    print(("PASS  " if ok else "FAIL  ") + name + (f"   [{detail}]" if detail != "" else ""), flush=True)


def s3(who, method, path, query=None, body=b"", headers=None, secret=None):
    """One request signed with AWS signature version 4. Returns (status, body)."""
    access, key = KEYS[who]
    amz = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    enc = lambda v: urllib.parse.quote(v, safe="-_.~")
    q = "&".join(f"{enc(k)}={enc(v)}" for k, v in sorted((query or {}).items()))
    h = {"host": urllib.parse.urlsplit(URL).netloc, "x-amz-date": amz,
         "x-amz-content-sha256": hashlib.sha256(body).hexdigest()}
    h.update(headers or {})
    names = ";".join(sorted(h))
    canon = "\n".join([method, path, q, "".join(f"{k}:{h[k]}\n" for k in sorted(h)), names, h["x-amz-content-sha256"]])
    scope = f"{amz[:8]}/{REGION}/s3/aws4_request"
    text = "\n".join(["AWS4-HMAC-SHA256", amz, scope, hashlib.sha256(canon.encode()).hexdigest()])
    k = ("AWS4" + (secret or key)).encode()
    for part in scope.split("/"):
        k = hmac.new(k, part.encode(), hashlib.sha256).digest()
    sig = hmac.new(k, text.encode(), hashlib.sha256).hexdigest()
    h["authorization"] = f"AWS4-HMAC-SHA256 Credential={access}/{scope}, SignedHeaders={names}, Signature={sig}"
    req = urllib.request.Request(URL + path + ("?" + q if q else ""), method=method, headers=h,
                                 data=body if method in ("PUT", "POST") else None)
    try:
        with urllib.request.urlopen(req, timeout=20) as r:
            return r.status, r.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()


def code(r):
    m = re.search(rb"<Code>([^<]+)</Code>", r[1])
    return f"{r[0]} {m.group(1).decode() if m else ''}".strip()


def ok(name, r):
    check(name, 200 <= r[0] < 300, code(r))


def denied(name, r):
    check(name + ": denied", r[0] == 403, code(r))


def versions(prefix):
    """(kind, version id, is latest) of everything under prefix, newest first."""
    r = s3("admin", "GET", f"/{BUCKET}", {"versions": "", "prefix": prefix})
    return [(kind.decode(), re.search(rb"<VersionId>([^<]*)<", x).group(1).decode(), b"<IsLatest>true<" in x)
            for kind, x in re.findall(rb"<(Version|DeleteMarker)>(.*?)</\1>", r[1], re.S)]


def rules():
    data, lock = f"{PREFIX}/{RUN}/data/aa", f"{PREFIX}/{RUN}/locks/l1"
    b, d, l = f"/{BUCKET}", f"/{BUCKET}/{data}", f"/{BUCKET}/{lock}"
    print("== gateway user: what it needs")
    ok("put an object", s3("gateway", "PUT", d, body=b"original"))
    check("get it", s3("gateway", "GET", d)[1] == b"original")
    r = s3("gateway", "GET", b, {"list-type": "2", "prefix": f"{PREFIX}/{RUN}/"})
    check("list under the prefix", r[0] == 200 and data.encode() in r[1], code(r))
    r = s3("gateway", "HEAD", f"{b}/{PREFIX}")
    check("HEAD on the bare prefix is 404, not 403 (rclone needs it)", r[0] == 404, r[0])
    ok("put a lock file", s3("gateway", "PUT", l, body=b"lock"))
    ok("delete the lock file", s3("gateway", "DELETE", l))
    check("the lock file is gone", s3("gateway", "GET", l)[0] == 404)

    print("== gateway user: what it must not do")
    denied("list the whole bucket", s3("gateway", "GET", b, {"list-type": "2"}))
    denied("list another prefix", s3("gateway", "GET", b, {"list-type": "2", "prefix": "other/"}))
    denied("put outside the prefix", s3("gateway", "PUT", f"{b}/other/x", body=b"x"))
    denied("delete backup data", s3("gateway", "DELETE", d))
    x = f"<Delete><Object><Key>{data}</Key></Object></Delete>".encode()
    r = s3("gateway", "POST", b, {"delete": ""}, x, {"content-md5": base64.b64encode(hashlib.md5(x).digest()).decode()})
    check("delete backup data in bulk: denied", b"AccessDenied" in r[1], code(r))
    check("the backup data is still there", s3("gateway", "GET", d)[1] == b"original")
    locked = [v[1] for v in versions(lock) if v[0] == "Version"]
    check("the deleted lock file has a version left", len(locked) == 1)
    if locked:
        denied("delete a version of a lock file", s3("gateway", "DELETE", l, {"versionId": locked[0]}))
    ok("(overwrite backup data: possible, hence versioning)", s3("gateway", "PUT", d, body=b"garbage"))
    old = [v[1] for v in versions(data) if not v[2]]
    check("the overwritten version is kept", len(old) == 1)
    if old:
        denied("delete the overwritten version", s3("gateway", "DELETE", d, {"versionId": old[0]}))
    off = b"<VersioningConfiguration><Status>Suspended</Status></VersioningConfiguration>"
    denied("turn versioning off", s3("gateway", "PUT", b, {"versioning": ""}, off))
    denied("replace the bucket policy", s3("gateway", "PUT", b, {"policy": ""}, b"{}"))
    denied("delete the bucket policy", s3("gateway", "DELETE", b, {"policy": ""}))
    denied("delete the bucket", s3("gateway", "DELETE", b))
    denied("use a wrong key", s3("gateway", "GET", d, secret="wrong"))

    print("== admin user")
    if old:
        check("read the overwritten version back", s3("admin", "GET", d, {"versionId": old[0]})[1] == b"original")
        ok("delete that version", s3("admin", "DELETE", d, {"versionId": old[0]}))
        check("only the newest version is left", len(versions(data)) == 1)
    ok("delete the object", s3("admin", "DELETE", d))
    check("that leaves a delete marker, not a hole", [v[0] for v in versions(data)] == ["DeleteMarker", "Version"])


def engine():
    print("== restic through the append-only gateway")
    for p in ("restic", "rclone"):
        if not shutil.which(p):
            check(f"{p} is on the PATH", False)
            return
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
    device = RUN + "-engine"

    class Stop(Exception):
        """A step failed that the next ones build on."""

    def remote(who):
        e = {"TYPE": "s3", "PROVIDER": "Other", "ENDPOINT": URL, "REGION": REGION, "NO_CHECK_BUCKET": "true",
             "ACCESS_KEY_ID": KEYS[who][0], "SECRET_ACCESS_KEY": KEYS[who][1]}
        # rclone reads every RCLONE_<FLAG> variable as a flag, and .env has RCLONE_VERSION
        clean = {k: v for k, v in os.environ.items() if not k.startswith("RCLONE_")}
        return dict(clean, RCLONE_CONFIG=conf, RESTIC_PASSWORD="lab-only",
                    **{"RCLONE_CONFIG_STORE_" + k: v for k, v in e.items()})

    with tempfile.TemporaryDirectory() as tmp:
        src, out, conf = tmp + "/src", tmp + "/out", tmp + "/rclone.conf"
        open(conf, "w").close()
        os.mkdir(src)
        for i in range(100):
            with open(f"{src}/f{i}", "wb") as f:
                f.write(os.urandom(4096 * (1 + i % 40)))
        with open(src + "/big", "wb") as f:
            f.write(os.urandom(300 << 20))   # several full packs, so multipart uploads
        with open(tmp + "/rclone.log", "w") as log:
            gw = subprocess.Popen(["rclone", "serve", "restic", "--addr", f"127.0.0.1:{port}", "--append-only",
                                   f"store:{BUCKET}/{PREFIX}"], env=remote("gateway"), stdout=log, stderr=log)
        try:
            up = False
            for _ in range(75):
                try:
                    socket.create_connection(("127.0.0.1", port), 1).close()
                    up = True
                    break
                except OSError:
                    time.sleep(0.2)
            if not up:
                with open(tmp + "/rclone.log") as f:
                    raise Stop("the rclone gateway did not start: " + f.read()[-500:])

            def restic(name, who, *a, want=True):
                repo = f"rest:http://127.0.0.1:{port}/{device}/" if who == "gateway" else f"rclone:store:{BUCKET}/{PREFIX}/{device}"
                r = subprocess.run(["restic", "--no-cache", "--pack-size", "128", "-r", repo, *a],
                                   env=remote(who), capture_output=True, text=True, timeout=300)
                good = (r.returncode == 0) == want
                check(name, good, f"exit {r.returncode}" + ("" if good else " " + r.stderr[-300:]))
                if not good:
                    raise Stop(name)

            restic("init", "gateway", "init")
            restic("backup", "gateway", "backup", src)
            with open(src + "/f1", "ab") as f:
                f.write(b"changed")
            restic("second backup", "gateway", "backup", src)
            restic("check --read-data", "gateway", "check", "--read-data")
            restic("restore", "gateway", "restore", "latest", "--target", out)
            check("the restored files are identical",
                  subprocess.run(["diff", "-r", src, out + src], capture_output=True).returncode == 0)
            r = s3("gateway", "GET", f"/{BUCKET}", {"list-type": "2", "prefix": f"{PREFIX}/{device}/locks/"})
            check("no lock files are left behind", r[0] == 200 and b"<Key>" not in r[1], code(r))
            restic("forget through the gateway: refused", "gateway", "forget", "--keep-last", "1", want=False)
            restic("forget and prune as the admin user", "admin", "forget", "--keep-last", "1", "--prune", "--max-unused", "0")
            restic("check after the prune", "admin", "check", "--read-data")
        except Stop as e:
            check("the restic run is complete", False, f"stopped at: {e}")
        finally:
            gw.terminate()
            gw.wait(10)


if "--again" in flags:
    print("== after a restart")
    n = len(versions(f"{PREFIX}/rules-"))
    check("the data of an earlier run is still there", n > 0, f"{n} versions")
rules()
if "--engine" in flags:
    engine()
print(f"\n{sum(results)} passed, {len(results) - sum(results)} failed")
sys.exit(0 if all(results) else 1)
