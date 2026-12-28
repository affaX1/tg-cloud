#!/usr/bin/env python3
"""The engine against a server that plays Telegram: ./test.py ENGINE FAKE"""
import base64, hashlib, http.client, json, os, pathlib, random, re, secrets, shutil, signal, socket, subprocess, sys, tempfile, time, urllib.parse, urllib.request

engine, player = map(os.path.abspath, sys.argv[1:3])
home = pathlib.Path(tempfile.mkdtemp(prefix="eng-", dir="/private/tmp"))
started = []
READ = """ObjC.import('CoreImage'); ObjC.import('AppKit')
function run([path]) {
  const image = $.CIImage.imageWithContentsOfURL($.NSURL.fileURLWithPath(path))
  const found = $.CIDetector.detectorOfTypeContextOptions('CIDetectorTypeQRCode', $(), $()).featuresInImage(image)
  return found.count ? ObjC.unwrap(found.objectAtIndex(0).messageString) : 'NOTHING'
}
"""


def start(*command, **more):
    process = subprocess.Popen(command, stdout=open(home / "log", "a"), stderr=subprocess.STDOUT, **more)
    started.append(process)
    return process


def wait(what, seconds=30):
    end = time.time() + seconds
    while time.time() < end:
        try:
            got = what()
            if got:
                return got
        except (OSError, http.client.HTTPException, ValueError):
            pass
        time.sleep(0.1)
    raise AssertionError(f"never happened, line {sys._getframe(1).f_lineno}")


class Line(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(120)
        self.sock.connect(str(home / "rc"))


def rc(call, ok=True, **values):
    line = Line("localhost")
    line.request("POST", "/" + call, json.dumps(values), {"Content-Type": "application/json"})
    answer = line.getresponse()
    out = json.loads(answer.read())
    assert (answer.status == 200) == ok, (call, out)
    return out if ok else out["error"]


def fake(path, **values):
    port = json.loads((home / "fake.json").read_text())["Control"]
    raw = urllib.request.urlopen(f"http://127.0.0.1:{port}{path}?" + urllib.parse.urlencode(values)).read()
    return json.loads(raw) if raw else None


def run_engine():
    (home / "rc").unlink(missing_ok=True)
    process = start(engine, "rcd", "--rc-addr", f"unix://{home}/rc", "--rc-no-auth", "--rc-serve", "--config", str(home / "conf"), "-v")
    wait(lambda: rc("rc/noop") == {})
    return process


def state(fs="a:"):
    return rc("telegram/state", fs=fs)


def sign_in(user, fs="a:"):
    code = wait(lambda: rc("telegram/signin", fs=fs).get("url"))
    (home / "code.png").write_bytes(base64.b64decode(rc("telegram/signin", fs=fs)["qr"]))
    read = subprocess.run(["osascript", "-l", "JavaScript", "-e", READ, str(home / "code.png")], capture_output=True, text=True).stdout.strip()
    assert read == code, (read, code)                       # a phone reads the same from the picture
    fake("/scan", url=code, user=user)


def posts():
    return {(c["ID"], p["ID"]): p for c in fake("/state")["channels"] for p in c["Posts"] or []}


def make(name, size):
    path = home / "in" / name
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(random.Random(name).randbytes(size))
    return path


def up(name, size, fs="disk:"):
    make(name, size)
    rc("operations/copyfile", srcFs=str(home / "in"), srcRemote=name, dstFs=fs, dstRemote=name)


def same(name, fs="disk:", like=None):
    out = home / "out" / "file"
    out.parent.mkdir(exist_ok=True)
    out.unlink(missing_ok=True)
    rc("operations/copyfile", srcFs=fs, srcRemote=name, dstFs=str(out.parent), dstRemote="file")
    return out.read_bytes() == (home / "in" / (like or name)).read_bytes()


def names(fs="disk:", path=""):
    return sorted(e["Path"] for e in rc("operations/list", fs=fs, remote=path, opt={"recurse": True})["list"])


def account(name, key, **more):
    values = dict(type="telegram", dir=home / name, api_id=1, api_hash="hash", part_size="3Mi", index_key=key, save_wait="1s", fake=home / "fake.json", **more)
    return f"[{name}]\n" + "".join(f"{k} = {v}\n" for k, v in values.items())


def main():
    start(player, str(home))
    wait(lambda: (home / "fake.json").exists())
    key = secrets.token_hex(32)
    hidden = [subprocess.run([engine, "obscure", secret], capture_output=True, text=True).stdout.strip() for secret in ("one", "two")]
    crypt = "".join(f"[{name}]\ntype = crypt\nremote = {of}:\npassword = {hidden[0]}\npassword2 = {hidden[1]}\nfilename_encoding = base32768\n" for name, of in (("disk", "a"), ("spare", "b")))
    (home / "conf").write_text(account("a", key) + account("b", key) + crypt)
    process = run_engine()

    # The sign-in: a code, a scan, and the password, wrong first.
    wait(lambda: state()["online"])
    assert not state()["signedIn"] and state()["limit"] == 2000
    assert "nobody is signed in" in rc("operations/copyfile", ok=False, srcFs=str(home), srcRemote="conf", dstFs="disk:", dstRemote="x")
    rc("telegram/password", ok=False, fs="a:", password="too early")
    assert rc("telegram/signin", fs="a:")["signedIn"] is False
    sign_in("first")
    asked = wait(lambda: (lambda s: s if s["password"] else None)(rc("telegram/signin", fs="a:")))
    assert asked["hint"] == "the usual", asked
    rc("telegram/password", fs="a:", password="wrong")
    assert wait(lambda: (lambda s: s if s["password"] else None)(rc("telegram/signin", fs="a:")))["trouble"] == "Wrong password."
    rc("telegram/password", fs="a:", password="cloud password")
    wait(lambda: state()["signedIn"])
    assert state()["name"] == "first"
    print("sign-in ok")

    # Files of every awkward size: empty, one part exactly, one byte over, several parts.
    part = 3 << 20
    for name, size in {"empty": 0, "one": 1, "Фото/день 1/a.jpg": 70000, "exact": part - 32 - 16 * 48, "over": part + 1, "big": 25_000_000}.items():
        up(name, size)
        assert same(name), name
    line = state()["channels"][0]
    assert line["name"] == "Telegram Disk" and line["selected"] and line["parts"] == len([p for p in posts().values() if not p["Name"].startswith("index-")])
    assert all(re.fullmatch(r"[0-9a-f]{24}\.bin|index-[\d-]+\.bin", p["Name"]) and p["Size"] <= part for p in posts().values())
    print("upload and download ok")

    # A piece from the middle, over the border of two parts.
    raw = (home / "in/big").read_bytes()
    for start_at, count in ((0, 10), (part - 5000, 20000), (24_999_990, 10), (12_345_678, 5_000_000)):
        got = subprocess.run(["curl", "-gs", "--unix-socket", str(home / "rc"), "-H", f"Range: bytes={start_at}-{start_at + count - 1}", "http://x/[disk:]/big"], capture_output=True).stdout
        assert got == raw[start_at:start_at + count], (start_at, count, len(got))

    # Copies and renames send nothing. A message goes only when the last file with it is gone and the index is saved.
    wait(lambda: not state()["unsaved"])
    sent = fake("/state")["sent"]
    rc("operations/copyfile", srcFs="disk:", srcRemote="big", dstFs="disk:", dstRemote="Copies/big 2")
    rc("operations/movefile", srcFs="disk:", srcRemote="big", dstFs="disk:", dstRemote="Copies/big 3")
    rc("sync/move", srcFs="disk:Фото", dstFs="disk:Pictures/Фото", deleteEmptySrcDirs=True)
    assert "Pictures/Фото/день 1/a.jpg" in names() and "Фото" not in names(), names()
    wait(lambda: not state()["unsaved"])
    assert fake("/state")["sent"] - sent < 100_000
    data = lambda: {k for k, p in posts().items() if not p["Name"].startswith("index-")}
    before = data()
    rc("operations/deletefile", fs="disk:", remote="Copies/big 3")
    wait(lambda: not state()["unsaved"] and not state()["loose"])
    assert data() == before and same("Copies/big 2", like="big")
    rc("operations/purge", fs="disk:", remote="Copies")
    wait(lambda: not state()["unsaved"] and not state()["loose"])
    assert len(before) - len(data()) == 8 and same("over"), (len(before), len(data()))
    print("copies, renames, deleting ok")

    # Replacing a file, and an upload that fails half way: the old file stays, no messages are left.
    was = data()
    make("over", part + 5)
    rc("operations/copyfile", srcFs=str(home / "in"), srcRemote="over", dstFs="disk:", dstRemote="over")
    assert same("over")
    wait(lambda: not state()["unsaved"] and not state()["loose"])
    assert len(data()) == len(was) and not data() >= was

    # Telegram asks to wait, the file references get old, the line breaks: nothing of it reaches the reader.
    up("big", 25_000_000)
    fake("/do", flood=2)
    assert same("big")
    fake("/do", expire=1)
    assert same("big")
    fake("/do", drop=1)
    assert same("big")
    make("later", 9_000_000)
    fake("/do", flood=2, drop=1)
    up("later", 9_000_000)
    assert same("later")
    # Without a connection the program waits quietly, and goes on by itself.
    def busy():
        minutes, seconds = subprocess.run(["ps", "-o", "time=", "-p", str(process.pid)], capture_output=True, text=True).stdout.strip().split(":")
        return int(minutes) * 60 + float(seconds)
    fake("/do", away=1, drop=1)
    reading = subprocess.Popen(["curl", "-gs", "-o", str(home / "read"), "--unix-socket", str(home / "rc"), "http://x/[disk:]/big"])
    wait(lambda: not state()["online"])
    was = busy()
    time.sleep(5)
    assert busy() - was < 1, busy() - was
    assert reading.poll() is None
    fake("/do", away=0)
    wait(lambda: state()["online"])
    assert reading.wait(30) == 0 and (home / "read").read_bytes() == (home / "in/big").read_bytes()
    print("waiting, old references, broken line ok")

    # The size of parts can be changed at any time.
    rc("telegram/part", fs="a:", size=1)
    rc("telegram/part", ok=False, fs="a:", size=4001)
    up("small parts", 2_500_000)
    assert sorted(p["Size"] for p in posts().values())[-1] == part and same("small parts") and state()["loose"] == 0
    rc("telegram/part", fs="a:", size=3)

    # A sign-out, another person, a restart: the new sign-in is kept.
    for user in ("second", "first"):
        wait(lambda: state("b:")["online"])
        sign_in(user, "b:")
        if user == "first":
            wait(lambda: rc("telegram/signin", fs="b:")["password"])
            rc("telegram/password", fs="b:", password="cloud password")
        wait(lambda: rc("telegram/signin", fs="b:")["signedIn"])
        if user == "second":
            rc("telegram/signout", fs="b:")
            wait(lambda: not state("b:")["signedIn"])
    process.send_signal(signal.SIGTERM)
    process.wait(20)
    process = run_engine()
    wait(lambda: state("b:")["signedIn"] and state()["signedIn"])
    assert state("b:")["name"] == "first"
    rc("telegram/signout", fs="b:")

    # A second channel for new files; the old ones stay readable.
    made = rc("telegram/channel", fs="a:", name="More")["id"]
    up("new", 4_000_000)
    assert {c["name"]: c["parts"] for c in state()["channels"]}["More"] == 2 and same("new") and same("big")
    rc("telegram/channel", fs="a:", id=min(c["id"] for c in state()["channels"]))
    rc("telegram/channel", ok=False, fs="a:", id=12345)
    assert not [c for c in state()["channels"] if c["id"] == made][0]["selected"]

    # After a restart everything is there, without a new sign-in. A killed upload leaves nothing.
    make("killed", 60_000_000)
    rc("operations/copyfile", _async=True, srcFs=str(home / "in"), srcRemote="killed", dstFs="disk:", dstRemote="killed")
    wait(lambda: state()["loose"] > 2)
    process.kill()
    process.wait()
    process = run_engine()
    wait(lambda: state()["signedIn"])
    assert "killed" not in names() and same("big") and same("new")
    wait(lambda: not state()["unsaved"])  # what the killed one left is saved without a new change
    up("after", 10)
    wait(lambda: not state()["unsaved"] and not state()["loose"])
    # A kill between Telegram's answer and the note about it leaves one message that nobody needs.
    extra = len(data()) - sum(c["parts"] for c in state()["channels"])
    print("left by the kill:", extra)
    assert 0 <= extra <= 1, extra
    print("second channel, restart ok")

    # Everything is checked by reading; one changed byte is found.
    assert rc("telegram/check", fs="disk:", files=100)["bad"] == []
    index = sorted((p["Name"], k) for k, p in posts().items() if p["Name"].startswith("index-"))
    assert len(index) == 5, index
    single = [k for k, p in posts().items() if p["Size"] == 10 + 48]
    fake("/do", channel=single[0][0], **{"break": single[0][1]})
    assert rc("telegram/check", fs="disk:", files=100)["bad"] == [e["Path"] for e in rc("operations/list", fs="disk:", remote="")["list"] if e["Path"] == "after"]
    rc("operations/deletefile", fs="disk:", remote="after")

    # A channel that deletes its messages after a while is told to stop, and the part is sent again.
    fake("/do", ttl=86400)
    make("lasting", 90)
    rc("operations/copyfile", ok=False, srcFs=str(home / "in"), srcRemote="lasting", dstFs="disk:", dstRemote="lasting")
    rc("operations/copyfile", srcFs=str(home / "in"), srcRemote="lasting", dstFs="disk:", dstRemote="lasting")
    assert same("lasting")
    rc("operations/deletefile", fs="disk:", remote="lasting")

    # A message that is gone is noticed too, although the file was just read.
    up("lost", 77)
    assert same("lost")
    lost = [k for k, p in posts().items() if p["Size"] == 77 + 48]
    fake("/do", channel=lost[0][0], hide=lost[0][1])
    assert len(rc("telegram/check", fs="disk:", files=100)["bad"]) == 1
    rc("operations/deletefile", fs="disk:", remote="lost")

    # The Mac is gone: another account that is in the channel, the key and the saved index give everything back.
    wait(lambda: not state()["unsaved"] and not state()["loose"])
    listed = names()
    wait(lambda: state("b:")["online"])
    sign_in("second", "b:")
    wait(lambda: rc("telegram/signin", fs="b:")["signedIn"])
    # The newest copy does not open, as one of another disk would not: the one before it is taken.
    for folder in ("only in both", "only in the newest"):
        rc("operations/mkdir", fs="disk:", remote=folder)
        rc("telegram/save", fs="a:")
    *_, (_, before), (message, newest) = sorted((k, p["Name"]) for k, p in posts().items() if p["Name"].startswith("index-"))
    fake("/do", channel=message[0], **{"break": message[1]})
    fake("/do", deaf=1)  # not being able to look is not the same as nothing there
    assert "no saved index" not in rc("telegram/recover", ok=False, fs="b:")
    fake("/do", deaf=0)
    assert rc("telegram/recover", fs="b:")["index"] == before
    assert names("spare:") == sorted([*listed, "only in both"]) and same("big", "spare:") and same("new", "spare:")
    rc("telegram/recover", ok=False, fs="b:")
    assert not re.search(rb"big|after|Pictures|day", b"".join((pathlib.Path(p["File"]).read_bytes() for p in posts().values() if p["Name"].startswith("index-"))))
    print("recovery with another account ok")

    # Files that are in Telegram already are taken over without sending them again.
    rc("telegram/signout", fs="b:")
    assert not state("b:")["signedIn"]
    process.send_signal(signal.SIGTERM)
    process.wait(20)
    shutil.rmtree(home / "b")
    found = [(k, p) for k, p in sorted(posts().items()) if p["Size"] == 3 << 20][:2]
    (home / "list.json").write_text(json.dumps({"channels": [{"id": found[0][0][0], "name": "Old", "selected": True}], "files": [
        {"path": "old/two parts", "size": 6 << 20, "time": 1_700_000_000_000_000_000, "parts": [{"c": k[0], "m": k[1], "s": p["Size"]} for k, p in found]},
        {"path": "old/nothing", "size": 0, "time": 1, "parts": []}, {"path": "old/folder", "folder": True}]}))
    process = run_engine()
    wait(lambda: state("b:")["online"])
    sign_in("second", "b:")
    wait(lambda: rc("telegram/signin", fs="b:")["signedIn"])
    sent = fake("/state")["sent"]
    assert rc("telegram/import", fs="b:", file=str(home / "list.json"))["files"] == 3
    assert names("b:") == ["old", "old/folder", "old/nothing", "old/two parts"]
    (home / "in/two").write_bytes(b"".join(pathlib.Path(p["File"]).read_bytes() for _, p in found))
    assert same("old/two parts", "b:", like="two") and fake("/state")["sent"] - sent < 100_000
    print("import ok")
    print("ENGINE OK")


try:
    main()
finally:
    for process in started:
        process.kill()
    if sys.exc_info()[0]:
        print((home / "log").read_text()[-3000:])
        print(home)
    else:
        shutil.rmtree(home)
