# Instructions for AI assistants

You are helping a person install and run tg-cloud on their Mac, or change its code. Do the steps in order and check each result before the next one. The person may never have used a terminal: run the commands yourself, and tell them in plain words, in their language, only what they have to do.

## Rules

1. **Secrets never go through you.** The `api_hash`, the disk password, the key for paper, Telegram codes and the QR code are typed, read or scanned by the person in a macOS window, in the browser or on the phone. Do not ask for them in the chat. If one is pasted there anyway, do not use or repeat it, and say that it should be changed.
2. **Never open, print, copy, commit or delete anything in `state/`.** It holds the encrypted image with the only key on this Mac. Deleting it to "start again" can make every file unreadable for ever.
3. **Do not show the address that `./disk web` prints.** The part after `#` opens the disk's page. Use `./disk web > /dev/null`: the browser opens by itself.
4. **Never create `~/TelegramDisk`.** The program makes it. Files in a folder made by hand stay on the Mac unencrypted.
5. Do not remove files from the Telegram channel, and do not run `./disk init` for someone who had this disk before: they need `./disk init --recover`.
6. Before you start, tell the person: Telegram promises no storage and can block an account. The only copy of anything important does not belong here.

## Install

### 1. Check the Mac

```bash
uname -s; sw_vers -productVersion; df -h ~ | tail -1; git --version; python3 --version; go version
```

| Needed | If it is missing |
| --- | --- |
| `Darwin`, macOS 12 or newer | Stop. The program does not run on Windows, Linux or a phone |
| 5 GB free, and later as much as the largest file | Ask the person to free some space |
| git, Python 3.9 or newer | `xcode-select --install`, the person presses Install in the window |
| Go 1.26 or newer | `brew install go`. Without Homebrew the person installs the package from <https://go.dev/dl/> |

Tested on macOS 27 with Apple silicon. For Intel it builds, but nobody has run it there yet: say so.

### 2. Download and build

Use a folder that stays and that iCloud does not sync, so not Desktop, Documents or Downloads.

```bash
git clone https://github.com/affaX1/tg-cloud.git ~/tg-cloud
cd ~/tg-cloud/engine && go build -trimpath -ldflags "-s -w" -o ../bin/tgdisk .
cd ~/tg-cloud && ./disk status
```

The first build downloads its parts and takes a few minutes, so allow at least ten. Right result: `Disk: locked`. If it says `unlocked`, this Mac already has a disk from another copy of the program. Stop, change nothing and tell the person: one Mac runs one copy.

### 3. The person gets their own Telegram app numbers

Tell them:

> Open <https://my.telegram.org>, sign in with your phone number and choose "API development tools". Fill in any title and a short name of Latin letters, choose Desktop, and press Create. Leave the page open: you will copy `api_id` and `api_hash` from it into two windows. Do not send them to me. In Telegram, also turn on Settings, Privacy and Security, Two-Step Verification.

If the site only says "ERROR", turning off the VPN and the ad blocker or trying another browser often helps.

### 4. Set up

Tell the person first:

> Small macOS windows will appear, one after another. Step 1: the `api_id`. Step 2: the `api_hash`. Step 3: a new password for the disk, at least 12 characters, then the same password again. Step 4: a long key. Write it on paper, then type its last 4 characters. If you lose both the password and the paper, nobody can bring the files back.

```bash
cd ~/tg-cloud && ./disk init > /dev/null
```

The command waits for the person, so run it without a short time limit. It needs the Mac's screen: not over SSH, and not in a sandbox without windows, network or `hdiutil`. `cancelled.` means that a window was closed: run it again. When it ends, the page opens in the browser.

### 5. Sign in

Tell the person:

> Press Sign In on the page. On your phone open Telegram, Settings, Devices, Link Desktop Device, and point it at the code. If you have a Telegram password, the page shows a button for it and a macOS window asks.

The program makes a private channel in that account by itself.

### 6. Check

```bash
cd ~/tg-cloud && ./disk status && mount | grep TelegramDisk
echo hello > ~/TelegramDisk/hello.txt; sleep 45; ./disk status
```

Right result: `Disk: unlocked`, a line with `TelegramDisk`, at the end `Waiting to upload: 0` and one or more files in the main account. Then remove `hello.txt`.

### 7. Hand over

Tell the person:

- The disk is the folder `TelegramDisk` in Finder, and the page in the browser. `./disk web` opens the page again.
- It locks after 10 minutes without use and after sleep. Unlock on the page asks for the password.
- Files put there through Telegram itself are not encrypted. Use Finder or the page.
- The paper key goes to a safe place, not into a photo on the phone.

## When something goes wrong

| What you see | What to do |
| --- | --- |
| `bin/tgdisk is missing` | The build did not finish, see step 2 |
| `the window did not appear` | The command has no access to the screen. Give the person the command to run in Terminal |
| `already set up` | The disk exists. Do not delete anything, use `./disk web` |
| `the disk did not unlock` | Most likely a wrong password. The person tries again |
| `the folder … is not empty` | Someone made `~/TelegramDisk` by hand. Ask the person where to move the files in it, then remove the empty folder |
| `the page did not start, is port … taken?` | `lsof -nP -iTCP:8790 -sTCP:LISTEN` shows by what |
| The sign-in window says it is checking the files | Normal for a disk that already has files. It can take minutes |
| Telegram asks to wait | The program waits by itself. Do not restart it |

More detail is in `state/vault/log` while the disk is unlocked. It can hold file names: ask the person before you read it. This is the one exception to rule 2.

## Update

Ask the person to close the files they have open on the disk: `./disk close` does not wait for them.

```bash
cd ~/tg-cloud && ./disk close && git pull
cd engine && go build -trimpath -ldflags "-s -w" -o ../bin/tgdisk .
pkill -f "$HOME/tg-cloud/disk _serve"; cd .. && ./disk web > /dev/null
```

What was not uploaded yet stays encrypted on the Mac and goes up after the next Unlock.

## Changing the code

| File | What it is |
| --- | --- |
| `disk` | The program: setup, lock, page server, links. Python, standard library only |
| `web.html`, `link.html` | The disk's page and the page behind a link. No build step, nothing loaded from other sites |
| `engine/telegram/` | The Telegram storage for rclone: `account.go` connection and parts, `index.go` list of parts, `save.go` its copy in the channel, `rc.go` commands for `disk` |
| `engine/faketelegram/` | Plays Telegram on this Mac for the tests |
| `engine/test.py`, `test.py` | The tests: the engine alone (20 seconds), and the whole program (a few minutes) |

Test without a Telegram account. The tests use their own folder and do not touch a real disk:

```bash
(cd engine && go vet ./... && go test ./telegram && go build -o /tmp/tgdisk . && go build -o /tmp/faketelegram ./faketelegram && ./test.py /tmp/tgdisk /tmp/faketelegram)
./test.py
```

Both must pass before a commit, and new logic needs a test in one of them. Never weaken these: files and names are encrypted before they leave the Mac, a part is deleted from the channel only after a list without it is saved, secrets are not in command lines, logs or the browser.
