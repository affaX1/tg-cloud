# tg-cloud

An encrypted macOS disk whose files live in a private Telegram channel. In Finder it is an ordinary folder.

- Files and their names are encrypted on the Mac. The channel holds only unreadable parts, 1 GB each by default.
- A second Telegram account can hold a full copy. You can start with one account and add the other later.
- The disk locks itself after sleep and after 10 idle minutes.
- The key and the cache sit in an encrypted macOS image that opens with your password.

Built on [Teldrive](https://github.com/tgdrive/teldrive) and [rclone](https://github.com/tgdrive/rclone).

![Photos on the disk, dark appearance](docs/photos.png)

![All files, light appearance](docs/files.png)

![Storage, light appearance](docs/storage.png)

## Disclaimer

**You use this at your own risk.** The program comes as is, without any warranty. The author is not responsible for lost, damaged or leaked files, for blocked accounts or channels, or for any other harm that comes from using it.

- Telegram promises no storage. It can close an account or a channel at any time, and the files in it are gone. **Do not keep the only copy of anything important here.**
- If both the password and the paper key are lost, nobody can recover the files, the author included.
- You are responsible for what you store and for following the [Telegram terms](https://telegram.org/tos), the [Telegram API terms](https://core.telegram.org/api/terms) and the law where you live.
- This is an independent project. It is not made, endorsed or supported by Telegram, Teldrive or rclone.

## What you need

- A Mac with Apple Silicon, Docker, Python 3.9 or newer
- One or two Telegram accounts on different phone numbers, each with two-step verification turned on
- Your own `api_id` and `api_hash` from [my.telegram.org](https://my.telegram.org) (API development tools)

## Setup

The rclone has to be the one from tgdrive, the usual one does not know Teldrive:

```bash
curl -LO https://github.com/tgdrive/rclone/releases/download/v1.76.1/rclone-v1.76.1-darwin-arm64.zip
echo "69364e1404abadce73996a1374af1f2132f3250d866a7af646edd26d5d0dad96  rclone-v1.76.1-darwin-arm64.zip" | shasum -a 256 -c
mkdir -p bin && unzip -jo rclone-v1.76.1-darwin-arm64.zip '*/rclone' -d bin
```

Then:

```bash
./disk init
```

Windows ask for the `api_id`, the `api_hash` and a password for the disk, and show a key to write down on paper. After that http://127.0.0.1:8791 opens. Sign in to Telegram there and the disk connects by itself.

To add the second account, sign in with it on the same page, then open Settings on the disk's page and press Connect and Save Now (or run `./disk close`, `./disk link`, `./disk copy`). The first account stays the main one. With one account there is no second copy.

> **Do not add files in Teldrive** (port 8791). It is only the engine that talks to Telegram and it does not encrypt. Add files on the disk's page or in Finder.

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
- **Settings.** Accounts, copies, channels, part size, appearance. A dot next to Settings means there are new files since the last Save Now.

The part size is a slider from 64 to 2000 MB in steps of 16 MB, because Teldrive checks files in blocks of 16. Files themselves can be of any size, they are cut into parts. Telegram Premium allows messages of 4 GB, but Teldrive and rclone stop at 2000 MB, so Premium does not change this limit.

The same with commands:

| Command | What it does |
| --- | --- |
| `./disk open` | opens the disk at `~/TelegramDisk` |
| `./disk close` | closes it. What is not uploaded yet stays encrypted and goes up after the next opening |
| `./disk copy` | saves the parts list to the channel, updates the second copy and checks everything |
| `./disk check` | downloads random pieces from each account and compares them |
| `./disk status` | how many files there are and what is still waiting |

The folder `~/TelegramDisk` exists only while the disk is open. Do not create it yourself: files in it would stay on the Mac unencrypted.

Measured on a home connection: 200 MB went up in 38 seconds and came down in 58, so a 20 GB file should take about an hour up and an hour and a half down. The Mac needs as much free space, because a file is first encrypted into the cache.

Run `./disk copy` (Save Now) after important uploads. Without a fresh parts list the files cannot be put together if the Mac is lost, and the second copy gets new files only this way. What you deleted or changed stays in the second copy for 30 more days, in the folder `trash`. In the main account it stays in the Teldrive trash and in the channel until you empty that trash at http://127.0.0.1:8791.

## Links for other people

Links need [Tailscale](https://tailscale.com), a free app, with Funnel allowed once in your account: the Share window opens that page. Nothing is uploaded anywhere else. The other person's browser talks to your Mac, and Tailscale passes the encrypted connection on without being able to read it.

- A link works while the Mac is awake and the disk is unlocked. "Keep working when I step away" keeps both that way while a link is on. Closing the lid still locks the disk.
- The way in from the internet is open only while at least one link is on. It leads to a separate small server that knows only the files behind the links, not the disk's page.
- People who can add files cannot replace or delete anything.
- Whoever has the link can open it, so set a password for anything private and send it separately. Five wrong passwords in a minute close that link for the rest of the minute.

## When something is lost

**The main account is blocked.** `./disk open b` opens the second copy for reading.

**The Mac or the database is gone.** The parts list is in the channel, in the files `index-DATE.sql.gz.bin`. Install the program again and:

1. run `./disk init --recover` and type the key from paper;
2. download the newest `index-*.bin` from the channel with the usual Telegram, keep its name;
3. run `./disk restore index-….bin`, then `./disk link`.

**Both the password and the paper key are lost.** The files cannot be recovered.

## What it protects from

| Who got access | What they see |
| --- | --- |
| to the channel | unreadable parts, their size, dates, and which parts belong to one file |
| to the Teldrive server | the same, and the Telegram sign-in: they can delete parts but not read them |
| to a Mac that is off or locked | a closed image that needs the password |
| to a link you created | the file or folder behind it, until you turn it off |
| to a Mac with the disk open | **everything on the disk** |

Teldrive answers only this Mac. Do not open its port to the internet without HTTPS and restricted access.

## Test

```bash
./test.py
```

Goes the whole way without Telegram: the parts sit in a Docker volume. It takes several minutes and about 15 GB of free space.
