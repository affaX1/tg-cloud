#!/usr/bin/env python3
"""Runs the whole disk without Telegram: engine/faketelegram plays it on this Mac.

Uses its own state folder, port and mount point, and removes them at the end. Needs Go. The engine itself: engine/test.py
./test.py upgrade: only the move from the version with Teldrive.
"""
import concurrent.futures, hashlib, json, os, re, shutil, signal, socket, subprocess, sys, tempfile, threading, time, urllib.error, urllib.parse, urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parent
WORK = Path(tempfile.mkdtemp(prefix="tgc-"))
STATE, MOUNT = WORK / "s", WORK / "m"
PORT = int(os.environ.get("TGC_TEST_PORT", 8793))
ENV = dict(os.environ, TGC_TEST="1", TGC_STATE=str(STATE), TGC_MOUNT=str(MOUNT), TGC_FAKE=str(WORK / "telegram/fake.json"), TGC_IDLE="99999", TGC_WEB_PORT=str(PORT),
           TGC_TAILSCALE=str(WORK / "tailscale"))
PASSWORD = "correct horse battery"
SECRET_NAME, SECRET_TEXT = "passport-scan.txt", b"TOP-SECRET-CONTENT " * 5000


def disk(*args, text="", ok=True):
    done = subprocess.run([str(ROOT / "disk"), *args], input=text, env=ENV, capture_output=True, text=True)
    print(f"--- disk {' '.join(args)} -> {done.returncode}\n{done.stdout}{done.stderr}")
    assert (done.returncode == 0) == ok, f"disk {args}: unexpected exit code {done.returncode}"
    return done.stdout + done.stderr


def play():
    """Starts the server that plays Telegram."""
    (WORK / "telegram").mkdir()
    subprocess.run(["go", "build", "-o", str(WORK / "faketelegram"), "./faketelegram"], cwd=ROOT / "engine", check=True)
    subprocess.Popen([str(WORK / "faketelegram"), str(WORK / "telegram")])
    for _ in range(100):
        if (WORK / "telegram/fake.json").exists():
            return
        time.sleep(0.1)
    raise AssertionError("the fake Telegram did not start")


def telegram(path, **values):
    control = json.loads((WORK / "telegram/fake.json").read_text())["Control"]
    raw = urllib.request.urlopen(f"http://127.0.0.1:{control}{path}?" + urllib.parse.urlencode(values)).read()
    return json.loads(raw) if raw else None


def in_channels(needle):
    """In what was sent, or in the names of the messages."""
    return subprocess.run(["grep", "-rlaF", needle, str(WORK / "telegram")], capture_output=True).stdout or needle in json.dumps(telegram("/state"))


def engine(name="a", command="state", **values):
    """What the engine knows about an account."""
    return json.loads(subprocess.run(["curl", "-sf", "--unix-socket", str(STATE / "rc.sock"), f"http://x/telegram/{command}", "-H", "Content-Type: application/json",
                                      "-d", json.dumps(dict(values, fs=name + ":"))], check=True, capture_output=True, text=True).stdout)


def sign_in(user, account="a"):
    """As the page does it: a code, the phone scans it, the password when the account has one."""
    disk("web")
    scanned = False
    for _ in range(200):
        code, raw = page("POST", f"/api/signin?account={account}")
        got = json.loads(raw or "{}")
        if code != 200 or got["signedIn"]:
            break
        if got.get("url") and not scanned:
            assert got["qr"].startswith("iVBOR")                 # a PNG
            telegram("/scan", url=got["url"], user=user)
            scanned = True
        if got["password"]:                                     # the window is not there in the test: straight to the engine
            engine(account, "password", password="cloud password")
        time.sleep(0.1)
    stop_page()
    return code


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
        time.sleep(0.5)
    raise AssertionError("upload did not finish")


def write_big(name):
    """150 MB of random bytes: 19 parts in the channel (tests use small parts)."""
    value = hashlib.sha256()
    with open(MOUNT / name, "wb") as file:
        for _ in range(150):
            block = os.urandom(2**20)
            value.update(block)
            file.write(block)
    return value.hexdigest()


def wait_half_uploaded():
    for _ in range(900):
        if engine()["loose"] > 1:
            return
        time.sleep(0.1)
    raise AssertionError("no part was stored while the upload was running")


def digest(path):
    value = hashlib.sha256()
    with open(path, "rb") as file:
        for block in iter(lambda: file.read(2**20), b""):
            value.update(block)
    return value.hexdigest()


def page(method, path, host=f"127.0.0.1:{PORT}", body=None, key=True):
    headers = {"Host": host, "X-Token": (STATE / "web-token").read_text() if key else "wrong"}
    request = urllib.request.Request(f"http://127.0.0.1:{PORT}" + urllib.parse.quote(path, safe="/?=&"), body, headers, method=method)
    try:
        with urllib.request.urlopen(request) as answer:
            return answer.status, answer.read()
    except urllib.error.HTTPError as error:
        return error.code, b""


def guest(method, path, body=None, cookie=""):
    """Someone on the internet who has a link: another port, and no key."""
    request = urllib.request.Request(f"http://127.0.0.1:{PORT + 5}" + urllib.parse.quote(path, safe="/?=&%"), body, {"Cookie": cookie}, method=method)
    try:
        with urllib.request.urlopen(request) as answer:
            return answer.status, answer.read(), answer.headers
    except urllib.error.HTTPError as error:
        return error.code, error.read(), error.headers


def tunnels():
    return subprocess.run(["pgrep", "-f", str(WORK / "tailscale")], capture_output=True, text=True).stdout.split()


def wait_tunnel(on):
    for _ in range(100):
        if bool(tunnels()) == on:
            return
        time.sleep(0.1)
    raise AssertionError(f"the way in from the internet should be {'on' if on else 'off'}")


def check_links():
    """Links for other people. The page server is running, the folder is Trip/Day 2 with a.txt."""
    (WORK / "tailscale").write_text("#!/bin/sh\necho 'Available on the internet:'; echo https://mac.example.ts.net/; sleep 999\n")
    (WORK / "tailscale").chmod(0o700)
    assert not tunnels()

    def link(path, **wish):
        code, answer = page("POST", f"/api/link?path={path}", body=json.dumps(wish).encode())
        assert code == 200, answer
        return json.loads(answer)["link"]
    assert page("POST", "/api/link?path=", body=b"{}")[0] == 400                          # never the whole disk
    assert page("POST", "/api/link?path=../s", body=b"{}")[0] == 400
    (MOUNT / "Trip/Day 2/sub").mkdir()
    (MOUNT / "Trip/Day 2/sub/b.txt").write_bytes(b"b")
    view = link("Trip/Day 2", who="Anna", hours=1)
    wait_tunnel(True)

    # A viewer reads the files of this link, and nothing around them.
    assert guest("GET", f"/s/{view}")[0] == 200
    names = {item["name"] for item in json.loads(guest("GET", f"/s/{view}/list")[1])["items"]}
    assert names == {"a.txt", "sub"}, names
    assert guest("GET", f"/s/{view}/file?path=a.txt")[1] == b"a" and guest("GET", f"/s/{view}/file?path=sub/b.txt")[1] == b"b"
    assert guest("GET", f"/s/{view}/file?path=a.txt")[2]["Content-Security-Policy"] == "default-src 'none'; sandbox"
    for path in ("..", "../a.txt", "../../evil.html", "/etc/hosts", "../../.telegram-disk.json", "../../.trash", str(MOUNT / "evil.html"), "none.txt"):
        for route in ("file", "list", "picture", "pages"):
            assert guest("GET", f"/s/{view}/{route}?path={path}")[0] == 404, (route, path)
    assert guest("PUT", f"/s/{view}/file?path=c.txt", b"c")[0] == 404 and not (MOUNT / "Trip/Day 2/c.txt").exists()
    for path in ("/", "/api/state", "/api/file?path=evil.html", f"/s/{'x' * 32}/list", f"/s/{view[:-1]}/list", f"/s/{view}/../../api/state"):
        assert guest("GET", path)[0] == 404, path
    assert page("GET", f"/s/{view}/list")[0] == 400                                       # and the disk's page knows no links

    # With the right to add: new files only, inside the folder only.
    both = link("Trip/Day 2", add=True)
    assert guest("PUT", f"/s/{both}/file?path=c.txt", b"c")[0] == 201 and (MOUNT / "Trip/Day 2/c.txt").read_bytes() == b"c"
    assert guest("PUT", f"/s/{both}/file?path=a.txt", b"other")[0] == 409 and (MOUNT / "Trip/Day 2/a.txt").read_bytes() == b"a"
    marks = subprocess.run(["xattr", "-p", "com.apple.quarantine", str(MOUNT / "Trip/Day 2/c.txt")], capture_output=True, text=True).stdout
    assert marks.startswith("0081;"), marks                                               # macOS asks before it opens a stranger's program
    for path in ("../up.txt", "", "._c.txt", ".trash/x.txt", ".DS_STORE", "new folder/x.txt"):
        assert guest("PUT", f"/s/{both}/file?path={path}", b"x")[0] in (400, 404, 500), path
    assert not (MOUNT / "Trip/Day 2/new folder").exists()
    assert not (MOUNT / "Trip/up.txt").exists()
    assert json.loads(guest("GET", f"/s/{link('Trip/a.txt', add=True)}/list")[1])["add"] is False       # a file takes no files

    # Turning a link off ends what is still running through it, and leaves no half of a file.
    brief = link("Trip/Day 2", add=True)
    line = socket.create_connection(("127.0.0.1", PORT + 5), timeout=20)
    line.sendall(f"PUT /s/{brief}/file?path=half.bin HTTP/1.0\r\nContent-Length: 90000000\r\n\r\n".encode() + bytes(2**20))
    time.sleep(1.5)
    assert (MOUNT / "Trip/Day 2/half.bin").exists() and page("POST", f"/api/unlink?link={brief}")[0] == 200
    try:
        for _ in range(60):
            line.sendall(bytes(2**20))
            time.sleep(0.05)
        raise AssertionError("the upload goes on through a link that is off")
    except OSError:
        pass
    time.sleep(0.5)
    assert not (MOUNT / "Trip/Day 2/half.bin").exists()

    # The same new name twice at the same moment: one of them wins, the other is told.
    for turn in range(12):
        answers = []
        threads = [threading.Thread(target=lambda n=n: answers.append(guest("PUT", f"/s/{both}/file?path=race{turn}.txt", b"%d" % n * 9)[0])) for n in range(4)]
        [thread.start() for thread in threads], [thread.join() for thread in threads]
        assert sorted(answers) == [201, 409, 409, 409], (turn, answers)

    # A password: asked for everything, a ticket is good for its own link, five wrong tries close the door.
    assert page("POST", "/api/link?path=Trip/Day 2", body=json.dumps({"password": "1234567"}).encode())[0] == 500
    closed, other = link("Trip/Day 2", password="пароль 1"), link("Trip/Day 2", password="другой пароль")
    assert all(guest("GET", f"/s/{closed}/{route}?path=a.txt")[0] == 401 for route in ("list", "file", "picture", "pages"))
    code, _, headers = guest("POST", f"/s/{closed}/enter", "пароль 1".encode())
    ticket = headers["Set-Cookie"].split(";")[0]
    assert code == 200 and "HttpOnly" in headers["Set-Cookie"] and guest("GET", f"/s/{closed}/file?path=a.txt", cookie=ticket)[1] == b"a"
    assert guest("GET", f"/s/{other}/list", cookie=ticket)[0] == 401
    assert [guest("POST", f"/s/{closed}/enter", b"wrong")[0] for _ in range(6)] == [403] * 5 + [429]
    assert guest("POST", f"/s/{closed}/enter", "пароль 1".encode())[0] == 429
    kept = (MOUNT / ".telegram-disk.json").read_text()
    assert "пароль 1" not in kept and "другой пароль" not in kept

    # The link follows the folder, stops in the trash, at its time, and when it is turned off.
    assert page("POST", "/api/move?path=Trip/Day 2&to=Trip/Day 9")[0] == 200 and guest("GET", f"/s/{view}/list")[0] == 200
    assert page("POST", "/api/trash?path=Trip/Day 9")[0] == 200 and guest("GET", f"/s/{view}/list")[0] == 404
    box = next(item["id"] for item in json.loads(page("GET", "/api/trash")[1]) if item["name"] == "Day 9")
    assert page("POST", f"/api/restore?id={box}")[0] == 200 and guest("GET", f"/s/{view}/list")[0] == 200
    assert page("POST", "/api/move?path=Trip/Day 9&to=Trip/Day 2")[0] == 200
    notes = json.loads((MOUNT / ".telegram-disk.json").read_text())
    notes["links"][view]["until"] = time.time() - 1
    (MOUNT / ".telegram-disk.json").write_text(json.dumps(notes))
    assert guest("GET", f"/s/{view}/list")[0] == 404 and guest("GET", f"/s/{both}/list")[0] == 200
    listed = [item for item in json.loads(page("GET", "/api/state")[1])["shared"] if "link" in item]
    assert view not in {item["link"] for item in listed} and not any("lock" in item or "salt" in item for item in listed)
    for item in listed:
        assert tunnels() and page("POST", f"/api/unlink?link={item['link']}")[0] == 200
        assert guest("GET", f"/s/{item['link']}/list")[0] == 404
    wait_tunnel(False)

    # Nobody at the Mac: the links go off before the disk locks. And stopping the page closes the way in too, however it stops.
    last = link("Trip/a.txt")
    wait_tunnel(True)
    (STATE / "links-away").touch()
    assert guest("GET", f"/s/{last}/list")[0] == 404
    wait_tunnel(False)
    (STATE / "links-away").unlink()
    wait_tunnel(True)
    os.kill(int(subprocess.run(["lsof", "-tnP", f"-iTCP:{PORT}", "-sTCP:LISTEN"], capture_output=True, text=True).stdout), signal.SIGKILL)
    wait_tunnel(False)
    disk("web")
    wait_tunnel(True)
    stop_page()
    wait_tunnel(False)
    disk("web")
    wait_tunnel(True)


def check_page():
    disk("web")
    assert page("GET", "/", key=False)[0] == 200              # the page itself holds nothing secret
    assert page("GET", "/api/state", key=False)[0] == 403
    assert page("GET", "/api/state", host=f"evil.example:{PORT}")[0] == 403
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
    with urllib.request.urlopen(f"http://127.0.0.1:{PORT}/api/file?path=evil.html&{reading}") as answer:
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
    state = json.loads(page("GET", "/api/state")[1])
    assert [(line["name"], line["selected"]) for line in state["channels"]] == [("Telegram Disk", True)] and state["limit"] == 2000, state["channels"]
    assert state["accounts"][0]["title"] == "first" and not state["accounts"][0]["premium"]
    assert page("POST", "/api/part?size=x")[0] == 500
    for size, kept in ((4000, 2000), (2, 8), (501, 501), (8, 8)):         # over the limit, under it, any number between
        assert page("POST", f"/api/part?size={size}")[0] == 200
        assert json.loads(page("GET", "/api/state")[1])["part"] == kept
    assert page("POST", "/api/channels?name=More")[0] == 200
    state = json.loads(page("GET", "/api/state")[1])
    assert {line["name"]: line["selected"] for line in state["channels"]} == {"Telegram Disk": False, "More": True}
    first = next(line["id"] for line in state["channels"] if line["name"] != "More")
    assert page("POST", f"/api/channels?id={first}")[0] == 200 and page("POST", "/api/channels?id=5")[0] == 500
    check_links()
    stop_page()


def stop_page():
    found = subprocess.run(["lsof", "-tnP", f"-iTCP:{PORT}", "-sTCP:LISTEN"], capture_output=True, text=True).stdout
    for pid in found.split():
        os.kill(int(pid), signal.SIGTERM)


def main():
    play()
    recovery = setup()
    assert len(recovery.replace(" ", "")) == 56
    disk("init", ok=False)                                   # never overwrites keys
    assert os.path.ismount(STATE / "vault") and not os.path.ismount(MOUNT)      # nobody signed in: no disk to put files on yet
    disk("copy", ok=False)
    assert sign_in("first") == 200
    assert os.path.ismount(MOUNT)
    (MOUNT / "early.txt").write_bytes(b"early")
    time.sleep(5)
    wait_uploaded()
    assert "Accounts answering: 1" in disk("copy")
    disk("close")
    assert "unlock the disk first" in disk("copy", ok=False)
    disk("open", "b", text=PASSWORD + "\n", ok=False)         # there is none yet
    assert not os.path.ismount(STATE / "vault")

    assert "password is wrong" in disk("open", text="wrong password\n", ok=False)
    assert not os.path.ismount(STATE / "vault")
    disk("open", text=PASSWORD + "\n")
    assert sign_in("first", "b") == 500                      # the same account is no second copy
    assert sign_in("second", "b") == 200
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
    assert engine()["channels"][1]["parts"] >= 17, engine()
    disk("close")
    assert not MOUNT.exists() and not os.path.ismount(STATE / "vault")
    assert not in_channels("TOP-SECRET") and not in_channels("passport") and not in_channels("big.bin")
    assert subprocess.run(["grep", "-rlaE", "TOP-SECRET|passport-scan|" + "0" * 32, str(STATE)], capture_output=True).stdout == b""

    # Closed in the middle of an upload: it starts again after opening, and what was sent is not left in the channel.
    disk("open", text=PASSWORD + "\n")
    telegram("/do", slow=50)
    want["closed.bin"] = write_big("closed.bin")
    wait_half_uploaded()
    assert "Files not uploaded yet: 1" in disk("close")
    telegram("/do", slow=0)
    disk("open", text=PASSWORD + "\n")
    wait_uploaded()

    # The line breaks in the middle of an upload: it goes on by itself.
    telegram("/do", slow=50)
    want["restart.bin"] = write_big("restart.bin")
    wait_half_uploaded()
    telegram("/do", drop=1, slow=0)
    time.sleep(5)
    wait_uploaded()
    disk("copy")
    assert not engine()["unsaved"] and not engine()["loose"]
    disk("close")
    assert in_channels("index-")                             # proves the search above can find names
    held = {c["Members"][0]: len(c["Posts"]) for c in telegram("/state")["channels"] if c["Posts"]}
    assert sorted(held) == [501, 502], held

    disk("open", "b", text=PASSWORD + "\n")
    assert {name: digest(MOUNT / name) for name in want} == want
    assert (MOUNT / "docs" / SECRET_NAME).read_bytes() == SECRET_TEXT
    assert (MOUNT / "early.txt").read_bytes() == b"early"
    disk("web")                                              # links of the main account do not open from the copy
    assert json.loads((MOUNT / ".telegram-disk.json").read_text())["links"]
    assert json.loads(page("GET", "/api/state")[1])["readOnly"]
    assert all(guest("GET", f"/s/{token}/list")[0] == 404 for token in json.loads((MOUNT / ".telegram-disk.json").read_text())["links"])
    stop_page()
    disk("close")

    # Deleted by mistake: gone from the disk, still in the trash of the second copy.
    disk("open", text=PASSWORD + "\n")
    (MOUNT / "closed.bin").unlink()
    want.pop("closed.bin")
    time.sleep(3)
    disk("copy")
    assert engine("b")["channels"][0]["parts"] - sum(line["parts"] for line in engine()["channels"]) >= 16, (engine(), engine("b"))
    disk("close")

    # The Mac is lost. Left: the channels and the paper key.
    shutil.rmtree(STATE)
    setup("--recover", recovery=recovery)
    telegram("/do", deaf=1)  # nothing can be looked for: no empty disk instead
    assert sign_in("first") == 500 and not os.path.ismount(MOUNT)
    telegram("/do", deaf=0)
    assert sign_in("first") == 200
    assert {name: digest(MOUNT / name) for name in want} == want
    assert (MOUNT / "docs" / SECRET_NAME).read_bytes() == SECRET_TEXT
    assert (MOUNT / ("я" * 126)).read_bytes() == b"long name"

    # The main channel is gone: the check says so and the second copy still opens.
    assert sign_in("second", "b") == 200
    disk("copy")
    telegram("/do", forget=501)
    assert "Main account: does not give the files back" in disk("check", ok=False)
    disk("close")
    disk("open", "b", text=PASSWORD + "\n")
    assert {name: digest(MOUNT / name) for name in want} == want
    disk("close")


def upgrade():
    """An installation of the old version, made by hand, and a "docker" that answers with its list of parts."""
    play()
    setup()
    assert sign_in("first") == 200
    want = {}
    for name, size in (("Папка/фото.jpg", 3_000_000), ("small.txt", 11), ("empty", 0), ("Папка/two parts", 12_000_000)):
        (MOUNT / name).parent.mkdir(exist_ok=True)
        want[name] = os.urandom(size)
        (MOUNT / name).write_bytes(want[name])
        time.sleep(4)                                        # one after another: their messages must not mix
        wait_uploaded()
    entries = json.loads(subprocess.run(["curl", "-sf", "--unix-socket", str(STATE / "rc.sock"), "http://x/operations/list", "-H", "Content-Type: application/json",
                                         "-d", json.dumps({"fs": "a:", "remote": "", "opt": {"recurse": True}})], check=True, capture_output=True).stdout)["list"]
    disk("close")
    line = telegram("/state")["channels"][0]
    posts, files = [post for post in line["Posts"] if not post["Name"].startswith("index-")], []
    for entry in entries:
        parts, left = [], 0 if entry["IsDir"] else entry["Size"]
        while left:                                          # the last part has the rest of the size, the ones before it are full
            size = left if left <= 8 * 2**20 else 8 * 2**20
            post = next(post for post in posts if post["Size"] == size)
            posts.remove(post)
            parts.append({"c": line["ID"], "m": post["ID"], "s": size})
            left -= size
        files.append({"path": entry["Path"], "folder": entry["IsDir"], "size": max(0, entry["Size"]), "time": 1_700_000_000_000_000_000, "parts": parts})
    (WORK / "list.json").write_text(json.dumps({"encrypted": False, "channels": [{"id": line["ID"], "name": "Old", "selected": True}], "files": files}))

    subprocess.run(["hdiutil", "attach", "-quiet", "-nobrowse", "-stdinpass", "-mountpoint", str(STATE / "vault"), str(STATE / "vault.sparsebundle")],
                   input=PASSWORD.encode(), check=True)
    for left_over in ("account-a", "cache-a"):
        shutil.rmtree(STATE / "vault" / left_over)
    for left_over in ("signed-in-a", "app.json", "rclone.conf"):
        (STATE / "vault" / left_over).unlink()
    dirty = STATE / "vault/cache-a/vfsMeta/disk/x"
    dirty.parent.mkdir(parents=True)
    dirty.write_text('{"Dirty": true}')
    subprocess.run(["hdiutil", "detach", "-quiet", str(STATE / "vault")], check=True)
    (STATE / "env").write_text("PORT=1\nAPP_ID=12345\nAPP_HASH=" + "0" * 32 + "\n")
    (STATE / "rclone.conf").write_text("[a]\nchunk_size = 512Mi\n")
    (STATE / "index-key").write_text("old")
    (WORK / "bin").mkdir()
    (WORK / "bin/docker").write_text(f'#!/bin/sh\ncase "$*" in *psql*) cat >/dev/null; cat "{WORK}/list.json";; esac\n')
    (WORK / "bin/docker").chmod(0o755)
    ENV["PATH"] = f"{WORK}/bin:" + ENV["PATH"]

    assert "1 files are not in Telegram yet" in disk("open", text=PASSWORD + "\n", ok=False) and (STATE / "env").exists()
    subprocess.run(["hdiutil", "attach", "-quiet", "-nobrowse", "-stdinpass", "-mountpoint", str(STATE / "vault"), str(STATE / "vault.sparsebundle")],
                   input=PASSWORD.encode(), check=True)
    shutil.rmtree(STATE / "vault/cache-a")
    subprocess.run(["hdiutil", "detach", "-quiet", str(STATE / "vault")], check=True)
    disk("open", text=PASSWORD + "\n")
    assert not [name for name in ("env", "rclone.conf", "index-key", "teldrive") if (STATE / name).exists()]
    assert sorted(file.name for file in (STATE / "vault/teldrive").iterdir()) == ["env", "index-key", "rclone.conf"]
    assert not os.path.ismount(MOUNT)
    sent = telegram("/state")["sent"]
    # A part that does not come back: the disk does not appear, and nothing is lost by trying again.
    broken = next(file for file in files if file["size"] > 10_000_000)["parts"][0]
    telegram("/do", channel=broken["c"], **{"break": broken["m"]}, all=1)
    assert sign_in("first") == 500 and not os.path.ismount(MOUNT)
    telegram("/do", channel=broken["c"], **{"break": broken["m"]}, all=1)
    disk("web")
    with concurrent.futures.ThreadPoolExecutor(2) as tabs:       # the one that comes second is told to wait, not asked for a code again
        answers = [json.loads(raw) for _, raw in tabs.map(lambda _: page("POST", "/api/signin?account=a"), range(2))]
    assert {"checking": True} in answers and any(answer.get("signedIn") for answer in answers), answers
    stop_page()
    assert {name: (MOUNT / name).read_bytes() for name in want} == want
    assert telegram("/state")["sent"] - sent < 1_000_000
    disk("close")
    assert not (STATE / "env").exists() and len(telegram("/state")["channels"]) == 1


if __name__ == "__main__":
    try:
        upgrade() if "upgrade" in sys.argv else main()
        print("ALL OK")
    finally:
        if "--keep" in sys.argv:
            print("kept:", WORK)
        else:
            stop_page()
            subprocess.run([str(ROOT / "disk"), "close"], env=ENV, capture_output=True)
            subprocess.run(["pkill", "-f", str(WORK / "faketelegram")])
            if not os.path.ismount(MOUNT) and not os.path.ismount(STATE / "vault"):
                shutil.rmtree(WORK)
