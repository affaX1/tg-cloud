#!/usr/bin/env python3
"""Runs the whole disk without Telegram: Teldrive keeps the "channels" in a Docker volume.

Uses its own state folder, port, mount point and Docker project, and removes them at the end.
"""
import hashlib, json, os, re, shutil, signal, subprocess, sys, tempfile, time, urllib.error, urllib.parse, urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parent
WORK = Path(tempfile.mkdtemp(prefix="tgc-"))
STATE, MOUNT = WORK / "s", WORK / "m"
ENV = dict(os.environ, TGC_TEST="1", TGC_STATE=str(STATE), TGC_MOUNT=str(MOUNT), TGC_PORT="8792", TGC_IDLE="99999", TGC_WEB_PORT="8793")
SQL_STORED = """SELECT count(*) FROM teldrive.upload_parts p JOIN teldrive.upload_sessions s ON s.id = p.upload_id
                WHERE s.state = 'open' AND p.state = 'stored' AND s.user_id = 101;"""
PASSWORD = "correct horse battery"
COMPOSE = ["docker", "compose", "-p", "tg-cloud-test", "--env-file", str(STATE / "env"),
           "-f", str(ROOT / "compose.yaml"), "-f", str(ROOT / "compose.test.yaml")]
SECRET_NAME, SECRET_TEXT = "passport-scan.txt", b"TOP-SECRET-CONTENT " * 5000


def disk(*args, text="", ok=True):
    done = subprocess.run([str(ROOT / "disk"), *args], input=text, env=ENV, capture_output=True, text=True)
    print(f"--- disk {' '.join(args)} -> {done.returncode}\n{done.stdout}{done.stderr}")
    assert (done.returncode == 0) == ok, f"disk {args}: unexpected exit code {done.returncode}"
    return done.stdout + done.stderr


def compose(*args, **kw):
    return subprocess.run([*COMPOSE, *args], check=True, capture_output=True, **kw).stdout


def sql(text):
    return compose("exec", "-T", "postgres", "psql", "-U", "teldrive", "-qAt", input=text.encode()).decode().strip()


def channels(command):
    """Runs a command over everything the fake Telegram holds."""
    return subprocess.run(["docker", "run", "--rm", "-v", "tg-cloud-test_telegram:/t:ro", "postgres:16-alpine",
                           "sh", "-c", command], capture_output=True).stdout


def in_channels(needle):
    return channels(f"grep -rlaF '{needle}' /t")


def setup(*extra, recovery=None):
    process = subprocess.Popen([str(ROOT / "disk"), "init", *extra], env=ENV, stdin=subprocess.PIPE,
                               stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, bufsize=0)
    process.stdin.write("12345\n" + "0" * 32 + "\n" + (recovery + "\n" if recovery else "") + (PASSWORD + "\n") * 2)
    process.stdin.flush()
    output = ""
    while recovery is None and len(re.findall(r"^[A-Z2-7]{4}(?: [A-Z2-7]{4}){6}\n", output, re.M)) < 2:
        char = process.stdout.read(1)
        assert char, output
        output += char
    if recovery is None:
        recovery = " ".join(re.findall(r"^([A-Z2-7]{4}(?: [A-Z2-7]{4}){6})$", output, re.M))
        process.stdin.write(recovery[-4:] + "\n")
        process.stdin.flush()
    rest = process.communicate()[0]
    assert process.returncode == 0, output + rest
    return recovery


def wait_uploaded():
    for _ in range(300):
        if "Waiting to upload: 0" in disk("status"):
            return
        time.sleep(2)
    raise AssertionError("upload did not finish")


def write_big(name):
    """1 GB of random bytes: 16 parts in the channel (tests use small parts)."""
    value = hashlib.sha256()
    with open(MOUNT / name, "wb") as file:
        for _ in range(1000):
            block = os.urandom(2**20)
            value.update(block)
            file.write(block)
    return value.hexdigest()


def wait_half_uploaded():
    for _ in range(900):
        if int(sql(SQL_STORED)):
            return
        time.sleep(0.2)
    raise AssertionError("no part was stored while the upload was open")


def digest(path):
    value = hashlib.sha256()
    with open(path, "rb") as file:
        for block in iter(lambda: file.read(2**20), b""):
            value.update(block)
    return value.hexdigest()


def page(method, path, host="127.0.0.1:8793", body=None, key=True):
    headers = {"Host": host, "X-Token": (STATE / "web-token").read_text() if key else "wrong"}
    request = urllib.request.Request("http://127.0.0.1:8793" + urllib.parse.quote(path, safe="/?=&"), body, headers, method=method)
    try:
        with urllib.request.urlopen(request) as answer:
            return answer.status, answer.read()
    except urllib.error.HTTPError as error:
        return error.code, b""


def list_is_behind():
    """What the page tells: were files uploaded after the parts list was saved?"""
    disk("web")
    state = json.loads(page("GET", "/api/state")[1])
    stop_page()
    return state["changed"] > time.mktime(time.strptime(state["index"], "%Y-%m-%d-%H%M%S"))


def check_page():
    disk("web")
    assert page("GET", "/", key=False)[0] == 200              # the page itself holds nothing secret
    assert page("GET", "/api/state", key=False)[0] == 403
    assert page("GET", "/api/state", host="evil.example:8793")[0] == 403
    assert page("GET", "/api/state?path=../s")[0] == 400
    assert page("PUT", "/api/file?path=../evil.txt", body=b"x")[0] == 400 and not (WORK / "evil.txt").exists()
    assert page("PUT", "/api/file?path=счёт.txt", body=b"from the page")[0] == 201
    assert page("PUT", "/api/file?path=счёт.txt", body=b"overwrite")[0] == 409
    assert (MOUNT / "счёт.txt").read_bytes() == b"from the page"
    state = json.loads(page("GET", "/api/state")[1])
    names = {item["name"] for item in state["items"]}
    assert "счёт.txt" in names and not any(name.startswith("._") for name in names), names

    # Pictures and videos: a key that reads files and does nothing else, and a policy that runs no script from the disk.
    (MOUNT / "evil.html").write_bytes(b"<script>steal()</script>")
    reading = f"key={state['key']}"
    assert page("GET", f"/api/file?path=evil.html&{reading}", key=False) == (200, b"<script>steal()</script>")
    with urllib.request.urlopen(f"http://127.0.0.1:8793/api/file?path=evil.html&{reading}") as answer:
        assert answer.headers["Content-Security-Policy"] == "default-src 'none'; sandbox"
    assert page("GET", f"/api/state?{reading}", key=False)[0] == 403
    assert page("POST", f"/api/trash?path=evil.html&{reading}", key=False)[0] == 403
    assert page("GET", f"/api/file?path=../s/env&{reading}", key=False)[0] == 400

    # Folders, moving, trash and back.
    assert page("POST", "/api/folder?path=Дом")[0] == 200
    assert page("POST", "/api/move?path=счёт.txt&to=Дом/счёт 2.txt")[0] == 200
    assert page("POST", "/api/move?path=evil.html&to=Дом/счёт 2.txt")[0] == 409
    assert page("POST", "/api/move?path=evil.html&to=../evil.html")[0] == 400
    assert {"name": "счёт 2.txt", "within": "Дом"}.items() <= {i["name"]: i for i in json.loads(page("GET", "/api/all")[1])}["счёт 2.txt"].items()
    for path in ("Дом/счёт 2.txt", "Дом"):
        assert page("POST", f"/api/trash?path={path}")[0] == 200
    assert not (MOUNT / "Дом").exists() and page("POST", "/api/trash?path=")[0] == 400
    waiting = {item["name"]: item["id"] for item in json.loads(page("GET", "/api/trash")[1])}
    assert set(waiting) == {"счёт 2.txt", "Дом"}, waiting
    assert page("POST", f"/api/restore?id={waiting['счёт 2.txt']}")[0] == 200
    assert (MOUNT / "Дом/счёт 2.txt").read_bytes() == b"from the page"
    assert page("POST", "/api/empty")[0] == 200 and json.loads(page("GET", "/api/trash")[1]) == []

    # A folder from the Mac makes its folders here, and never outside the disk.
    assert page("PUT", "/api/file?path=Trip/Day 1/a.txt", body=b"a")[0] == 201
    assert (MOUNT / "Trip/Day 1/a.txt").read_bytes() == b"a"
    assert page("PUT", "/api/file?path=../out/a.txt", body=b"a")[0] == 400 and not (WORK / "out").exists()

    # Bookmarks follow the file to its new folder, into the trash and back.
    assert page("POST", "/api/bookmark?path=Trip/Day 1/a.txt")[0] == 200
    assert page("POST", "/api/move?path=Trip/Day 1&to=Trip/Day 2")[0] == 200
    state = json.loads(page("GET", "/api/state")[1])
    assert [(item["within"], item["name"]) for item in state["bookmarks"]] == [("Trip/Day 2", "a.txt")]
    assert page("POST", "/api/bookmark?path=../s/env")[0] == 400

    # Which pictures are blurred: a folder's own choice replaces the ones inside it and moves with it.
    for path in ("Trip/Day 2/a.txt&off=1", "Trip/Day 2", "&off=1"):
        assert page("POST", f"/api/cover?path={path}")[0] == 200
    assert page("POST", "/api/move?path=Trip/Day 2&to=Trip/Day 3")[0] == 200
    state = json.loads(page("GET", "/api/state")[1])
    assert state["covers"] == {"Trip/Day 3": True, "": False}, state["covers"]
    assert page("POST", "/api/cover?path=../s")[0] == 400 and page("POST", "/api/move?path=Trip/Day 3&to=Trip/Day 2")[0] == 200
    assert not any(item["name"].startswith(".telegram-disk") for item in json.loads(page("GET", "/api/state")[1])["items"])

    # Copying happens in Telegram; a second copy gets its own name.
    time.sleep(5)
    wait_uploaded()
    assert page("POST", "/api/copy?path=Trip/Day 2/a.txt&to=Trip/a.txt")[0] == 200
    assert (MOUNT / "Trip/a.txt").read_bytes() == b"a"
    assert page("POST", "/api/copy?path=Trip/a.txt&to=Trip/a.txt")[0] == 200 and (MOUNT / "Trip/a copy.txt").read_bytes() == b"a"
    assert page("POST", "/api/copy?path=Trip&to=../s/Trip")[0] == 400

    # Sharing takes files of the disk only; no window opens without `way`.
    assert page("POST", "/api/share", body=json.dumps(["Trip/a.txt"]).encode())[0] == 200
    assert page("POST", "/api/share", body=json.dumps(["../s/env"]).encode())[0] == 400

    # Channels and the part size.
    assert json.loads(page("GET", "/api/storage")[1])["parts"] > 0
    lines = json.loads(page("GET", "/api/channels")[1])
    assert [line["selected"] for line in lines["channels"]] == [True], lines
    for size in ("4000", "2016", "500", "48", "x"):           # over the limit, not a multiple of 16, under it, not a number
        assert page("POST", f"/api/part?size={size}")[0] in (400, 500), size
    assert "chunk_size = 64Mi" in (STATE / "rclone.conf").read_text()
    assert page("POST", "/api/part?size=496")[0] == 200 and json.loads(page("GET", "/api/state")[1])["part"] == 496
    assert page("POST", "/api/part?size=64")[0] == 200 and "chunk_size = 64Mi" in (STATE / "rclone.conf").read_text()
    stop_page()


def stop_page():
    found = subprocess.run(["lsof", "-tnP", "-iTCP:8793", "-sTCP:LISTEN"], capture_output=True, text=True).stdout
    for pid in found.split():
        os.kill(int(pid), signal.SIGTERM)


def main():
    recovery = setup()
    assert len(recovery.replace(" ", "")) == 56
    disk("init", ok=False)                                   # never overwrites keys
    disk("link", ok=False)                                   # nobody signed in yet
    sql("INSERT INTO teldrive.users (user_id, username) VALUES (101, 'first');")
    assert "There is no second copy yet" in disk("link")           # one account is enough to start
    disk("open", text=PASSWORD + "\n")
    (MOUNT / "early.txt").write_bytes(b"early")
    time.sleep(5)
    wait_uploaded()
    disk("link", ok=False)                                   # would replace the key the open disk uses
    disk("close")
    disk("copy")
    disk("open", "b", ok=False)
    sql("INSERT INTO teldrive.users (user_id, username) VALUES (202, 'second');")
    assert "Second copy: second" in disk("link")

    assert "password is wrong" in disk("open", text="wrong password\n", ok=False)
    assert not os.path.ismount(STATE / "vault")
    disk("open", text=PASSWORD + "\n")
    (MOUNT / "docs").mkdir()
    (MOUNT / "docs" / SECRET_NAME).write_bytes(SECRET_TEXT)
    downloaded = WORK / "downloaded.txt"
    downloaded.write_bytes(b"from the web")
    subprocess.run(["xattr", "-w", "com.apple.quarantine", "0081;0;Safari;", str(downloaded)], check=True)
    subprocess.run(["cp", str(downloaded), str(MOUNT)], check=True)
    assert (MOUNT / "downloaded.txt").read_bytes() == b"from the web"
    check_page()
    (MOUNT / ("я" * 126)).write_bytes(b"long name")           # as long as macOS allows with its ._ file
    want = {"big.bin": write_big("big.bin")}
    time.sleep(5)
    wait_uploaded()
    disk("close")
    assert not MOUNT.exists() and not os.path.ismount(STATE / "vault")
    assert not in_channels("TOP-SECRET") and not in_channels("passport") and not in_channels("big.bin")
    assert subprocess.run(["grep", "-rlaE", "TOP-SECRET|passport-scan", str(STATE)], capture_output=True).stdout == b""
    parts = int(sql("SELECT count(*) FROM teldrive.file_parts;"))
    assert parts >= 17, parts

    # Closed in the middle of an upload: it starts again after opening.
    disk("open", text=PASSWORD + "\n")
    want["closed.bin"] = write_big("closed.bin")
    wait_half_uploaded()
    assert "Files not uploaded yet: 1" in disk("close")
    disk("open", text=PASSWORD + "\n")
    assert int(sql(SQL_STORED)) == 0
    wait_uploaded()

    # The server restarts in the middle of an upload: rclone retries by itself.
    want["restart.bin"] = write_big("restart.bin")
    wait_half_uploaded()
    compose("restart", "-t", "1", "teldrive")
    time.sleep(5)
    wait_uploaded()
    disk("close")

    assert list_is_behind()
    disk("copy")
    assert in_channels("index-")                             # proves the search above can find names
    assert int(sql("SELECT count(DISTINCT channel_id) FROM teldrive.channels;")) == 2
    assert not list_is_behind()
    disk("open", "b", text=PASSWORD + "\n")
    assert {name: digest(MOUNT / name) for name in want} == want
    assert (MOUNT / "docs" / SECRET_NAME).read_bytes() == SECRET_TEXT
    assert (MOUNT / "early.txt").read_bytes() == b"early"
    disk("close")

    # Deleted by mistake: gone from the disk, still in the trash of the second copy.
    disk("open", text=PASSWORD + "\n")
    (MOUNT / "closed.bin").unlink()
    want.pop("closed.bin")
    time.sleep(3)
    disk("close")
    disk("copy")
    trash = subprocess.run([str(ROOT / "bin/rclone"), "--config", str(STATE / "rclone.conf"), "lsf", "-R", "--files-only",
                            "--min-size", "900M", "b:trash"], capture_output=True, text=True).stdout
    assert len(trash.splitlines()) == 1, trash               # macOS also keeps a tiny ._ file next to it

    # The Mac and the database are lost. Left: the channels and the paper key.
    documents = json.loads(channels("cat /t/state.json"))["documents"].values()
    name, document = max((d["fileName"], d["id"]) for d in documents if d["fileName"].startswith("index-"))
    saved = WORK / name
    saved.write_bytes(channels(f"cat /t/documents/{document}.bin"))
    compose("down")
    subprocess.run(["docker", "volume", "rm", "tg-cloud-test_db"], check=True, capture_output=True)
    shutil.rmtree(STATE)
    setup("--recover", recovery=recovery)
    disk("restore", str(saved))
    disk("link")
    disk("open", text=PASSWORD + "\n")
    assert {name: digest(MOUNT / name) for name in want} == want
    assert (MOUNT / "docs" / SECRET_NAME).read_bytes() == SECRET_TEXT
    assert (MOUNT / ("я" * 126)).read_bytes() == b"long name"
    disk("close")

    # The main channel is gone: the check says so and the second copy still opens.
    channel = int(sql("SELECT channel_id FROM teldrive.channels WHERE user_id = 101;"))
    compose("stop", "-t", "2", "teldrive")
    state = json.loads(channels("cat /t/state.json"))
    state["messages"] = {key: m for key, m in state["messages"].items() if m["channelId"] != channel}
    subprocess.run(["docker", "run", "--rm", "-i", "-v", "tg-cloud-test_telegram:/t", "postgres:16-alpine", "sh", "-c",
                    "cat > /t/state.json"], input=json.dumps(state).encode(), check=True)
    compose("start", "teldrive")
    time.sleep(3)
    assert "Main account: does not give the files back" in disk("copy", ok=False)
    disk("open", "b", text=PASSWORD + "\n")
    assert {name: digest(MOUNT / name) for name in want} == want
    disk("close")


if __name__ == "__main__":
    try:
        main()
        print("ALL OK")
    finally:
        if "--keep" in sys.argv:
            print("kept:", WORK)
        else:
            stop_page()
            subprocess.run([str(ROOT / "disk"), "close"], env=ENV, capture_output=True)
            if (STATE / "env").exists():
                subprocess.run([*COMPOSE, "down", "-v"], capture_output=True)
            if not os.path.ismount(MOUNT) and not os.path.ismount(STATE / "vault"):
                shutil.rmtree(WORK)
