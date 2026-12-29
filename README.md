# tg-cloud

An encrypted macOS disk whose files live in a private Telegram channel. In Finder it is an ordinary folder.

- Files and their names are encrypted on the Mac. The channel holds only unreadable parts, 1 GB each by default.
- A second Telegram account can hold a full copy. You can start with one account and add the other later.
- The disk locks itself after sleep and after 10 idle minutes.
- The key and the cache sit in an encrypted macOS image that opens with your password.

It is one small program with no server and no database behind it. The engine in `engine/` is [rclone](https://github.com/rclone/rclone) with one more kind of storage, a Telegram channel, written on top of [gotd](https://github.com/gotd/td).

![Photos on the disk, dark appearance](docs/photos.png)

![All files, light appearance](docs/files.png)

![Storage, light appearance](docs/storage.png)

## Disclaimer

**You use this at your own risk.** The program comes as is, without any warranty. The author is not responsible for lost, damaged or leaked files, for blocked accounts or channels, or for any other harm that comes from using it.

- Telegram promises no storage. It can close an account or a channel at any time, and the files in it are gone. **Do not keep the only copy of anything important here.**
- If both the password and the paper key are lost, nobody can recover the files, the author included.
- You are responsible for what you store and for following the [Telegram terms](https://telegram.org/tos), the [Telegram API terms](https://core.telegram.org/api/terms) and the law where you live.
- This is an independent project. It is not made, endorsed or supported by Telegram, rclone or gotd.

## What you need

- A Mac with macOS 12 or newer (tested on macOS 27 with Apple silicon). There is no version for Windows, Linux or phones
- Python 3.9 or newer, git, and [Go](https://go.dev/dl/) 1.26 or newer to build the engine
- One or two Telegram accounts on different phone numbers, each with two-step verification turned on
- Your own `api_id` and `api_hash` from [my.telegram.org](https://my.telegram.org) (API development tools)

## Setup with an AI assistant

Any assistant that can run commands on your Mac can do the installation. Give it this:

```text
Install https://github.com/affaX1/tg-cloud on this Mac. First read AGENTS.md in that repository and follow it step by step. I have never done this before: do everything you can yourself and tell me simply what I have to do. Do not ask me for passwords, keys or codes in the chat.
```

You type the passwords and keys yourself, into small macOS windows. The assistant does not need to see them.

## Setup by hand

```bash
git clone https://github.com/affaX1/tg-cloud.git ~/tg-cloud && cd ~/tg-cloud
(cd engine && go build -trimpath -ldflags "-s -w" -o ../bin/tgdisk .)
./disk init
```

Small macOS windows ask for the `api_id`, the `api_hash` and a password for the disk, and show a key to write down on paper. After that the disk's page opens. Press Sign In there and scan the code with Telegram on your phone: Settings, Devices, Link Desktop Device. The password of two-step verification, if you have one, is typed in a macOS window. Then the disk appears.

To add the second account, press Add next to Second copy in Settings and scan the code with that account. The first account stays the main one. With one account there is no second copy.

The program shows up in Telegram under Settings, Devices. Ending it there signs this Mac out, the files stay.

## Every day

```bash
./disk web
```

This opens the disk's page. It works only on this Mac and only through the link with a key that the command gives. The page never asks for the password: you type it in a macOS window.

- **Files.** Folders, categories, recent files, bookmarks, search with filters, sorting, list and icons. Drop files or whole folders to upload them. Uploads shows what is still on its way.
- **Selection.** Click, ⌘ click, ⇧ click or ⌘A, then cut, copy, bookmark, rename, share, download, move or delete. ⌘C, ⌘X, ⌘V and ⌘⌫ work as in Finder. A copy is made inside Telegram, nothing is downloaded.
- **Categories.** Photos, videos, music, documents, archives and other fold away in the sidebar. Settings chooses which of them are listed.
- **Hidden photos and videos.** Off by default. Hidden ones are blurred until you click them, and blur again when you leave the folder. Settings turns this on for the whole disk, the menu of a file or folder only for that one. It is a cover against someone looking at the screen, not extra encryption.
- **Preview.** Photos with zoom and rotation, videos, music, PDF and text.
- **Share.** Sends a copy through macOS (AirDrop, Messages, Telegram and others), or creates a link that opens in any browser. A link shows one file or folder, can have a password and an end date, and can let people add files to the folder. Make one for each person, and turn off just that one later.
- **Storage.** What takes the space, the largest files, and how much is in Telegram and on this Mac.
- **Trash.** What you delete on the page waits there until you empty it. What you delete in Finder does not go there.
- **Settings.** Accounts, copies, channels, part size, appearance.

The part size is a slider from 64 to 2000 MB, up to 4000 MB with Telegram Premium. Files themselves can be of any size, they are cut into parts.

The same with commands:

| Command | What it does |
| --- | --- |
| `./disk open` | opens the disk at `~/TelegramDisk` |
| `./disk close` | closes it. What is not uploaded yet stays encrypted and goes up after the next opening |
| `./disk copy` | saves the parts list to the channel, updates the second copy and checks everything |
| `./disk check` | downloads random pieces of files from each account. The encryption notices every changed byte |
| `./disk status` | how many files there are and what is still waiting |

The folder `~/TelegramDisk` exists only while the disk is open. Do not create it yourself: files in it would stay on the Mac unencrypted.

Measured on a home connection: 200 MB went up in 38 seconds and came down in 58, so a 20 GB file should take about an hour up and an hour and a half down. The Mac needs as much free space, because a file is first encrypted into the cache.

The list of parts saves itself to the channel, encrypted, half a minute after every change and when the disk closes. Without it the files cannot be put together if the Mac is lost.

The second copy gets new files when you press Save Now or run `./disk copy`. What you deleted or changed stays there for 30 more days, in the folder `trash`. In the main account the parts of deleted files leave the channel right after the next saved list.

Use one disk on one Mac at a time. Two Macs that write to the same channel do not know about each other's files.

## Links for other people

Links need [Tailscale](https://tailscale.com), a free app, with Funnel allowed once in your account: the Share window opens that page. Nothing is uploaded anywhere else. The other person's browser talks to your Mac, and Tailscale passes the encrypted connection on without being able to read it.

- A link works while the Mac is awake and the disk is unlocked. "Keep working when I step away" keeps both that way while a link is on. Closing the lid still locks the disk.
- The way in from the internet is open only while at least one link is on. It leads to a separate small server that knows only the files behind the links, not the disk's page.
- People who can add files cannot replace or delete anything.
- Whoever has the link can open it, so set a password for anything private and send it separately. Five wrong passwords in a minute close that link for the rest of the minute.

## When something is lost

**The main account is blocked.** `./disk open b` opens the second copy for reading.

**The Mac is gone.** Install the program on another one, run `./disk init --recover` and type the key from paper. Then sign in on the page with an account that is in the channel. The newest list of parts is found there and the disk opens with everything in it.

**Both the password and the paper key are lost.** The files cannot be recovered.

## What it protects from

| Who got access | What they see |
| --- | --- |
| to the channel | unreadable parts with random names, their size and dates |
| to a Mac that is off or locked | a closed image that needs the password |
| to a link you created | the file or folder behind it, until you turn it off |
| to a Mac with the disk open | **everything on the disk** |

The Telegram sign-in, the key and the list of parts sit in the closed image too, so a locked Mac gives none of them away.

## Moving from the version with Teldrive

Start Docker once more, lock the disk, update the program, build the engine as above and unlock the disk. Nothing is uploaded again: the parts stay where they are, only the list of them moves. Then press Sign In on the page and use the same Telegram account. Before the disk appears, a piece of every file is read back from Telegram and checked. Until you are sure, keep the Docker volumes and the folder `state/vault/teldrive`, which is there while the disk is unlocked: they are the way back. A second copy is made anew.

## Test

```bash
./test.py
```

Goes the whole way without Telegram: `engine/faketelegram` plays it on this Mac, speaking the real protocol. It takes a few minutes. The engine alone, in 20 seconds:

```bash
cd engine && go build -o /tmp/tgdisk . && go build -o /tmp/faketelegram ./faketelegram && ./test.py /tmp/tgdisk /tmp/faketelegram
```
