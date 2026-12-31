# rTelegram

Manage rTorrent through a Telegram bot.

<img src="https://raw.githubusercontent.com/pyed/rtelegram/master/demo.gif" width="400" alt="rTelegram demonstration" />

Send it a magnet link or a torrent file, and it adds that, and tells you when it
is done. It shows and changes your torrents with buttons, and it can also:

- **Add new releases by itself**, from searches with Prowlarr or Jackett and from
  RSS feeds: [Find and watch](#find-and-watch).
- **Act on torrents by rules**: stop, label, move, or remove what has seeded
  enough, or only while the disk is full: [Rules](#rules).
- **Give you the files**, in the chat or as links to files of any size that a
  player at home opens: [Files](#files).
- **Find what a disk has damaged**, and have it downloaded again:
  [Damaged data](#damaged-data).
- **Look after the library**: move data to [other folders](#moving-data), give
  torrents [a tracker's new address](#when-a-tracker-moves), remove
  [those a tracker deleted](#unregistered-torrents), and find
  [data no torrent uses](#leftovers).
- **Keep you informed**: [notifications](#notifications), a
  [status message](#status-message), [digests](#digests), and graphs of your
  [traffic](#traffic) and free space.
- **Leave room for others** with [speed limits](#speed-limits) at night, or for a
  few hours.

It is made for libraries of thousands of torrents, on a server or a NAS, and is
tested with rTorrent 0.9.8, 0.16.12, and the newest.

## Install

Download a binary from the
[release page](https://github.com/pyed/rtelegram/releases), or build with Go
1.26 or newer; an older 1.26 fetches Go 1.26.12, the first without known
vulnerabilities that affect rtelegram:

```sh
go install github.com/pyed/rtelegram/v3@latest
```

Then [set it up](#set-up), and let it
[start with the system](#start-with-the-system). On a NAS, or wherever
rTorrent runs in a container, you can [run it in Docker](#run-it-in-docker)
instead.

## Set up

1. **Give rTorrent an SCGI endpoint.** rTorrent must be built with XML-RPC
   support. Add one of these to `rtorrent.rc` and restart rTorrent:

   ```
   # A local socket (preferred). Run rtelegram as the same user as rTorrent,
   # or keep the socket in a directory only those users can reach.
   network.scgi.open_local = /home/user/rtorrent/rpc.socket

   # Or loopback TCP.
   network.scgi.open_port = 127.0.0.1:5000
   ```

   Of rTorrent 0.16, run 0.16.19 or newer. Up to 0.16.12 it can freeze when a
   tracker answers, until somebody restarts it, and up to 0.16.18 crash when a
   torrent is removed while it runs. 0.9.8 does neither. When a newer one ends
   with `Command "…" does not exist`, your `rtorrent.rc` has the old name of a
   command: replace it, or start rTorrent with `-D`.

   If rTorrent is only reachable through a web server's XML-RPC endpoint, as
   on many seedboxes and with ruTorrent or Transdroid, use that URL instead:
   `RT_URL=https://user:password@seedbox.example/RPC2`.

2. **Create a bot.** Message [@BotFather](https://t.me/BotFather), send
   `/newbot`, and follow the prompts. It replies with the bot's token.

3. **Find your numeric Telegram user ID.** Start the bot with a placeholder
   ID, and message it privately:

   ```sh
   RT_TOKEN=123456:secret RT_MASTERS=1 rtelegram -url /home/user/rtorrent/rpc.socket
   ```

   While the only master is the placeholder `1`, the bot replies with your
   user ID, and its log shows it too
   (`Telegram user ID ... is not a master`). Stop it with Ctrl+C.

4. **Run it with your ID.**

   ```sh
   RT_TOKEN=123456:secret RT_MASTERS=123456789 rtelegram -url /home/user/rtorrent/rpc.socket
   ```

   Type `/` in the chat for the command menu, or send `/help`.

5. **Start it with the system.** Stop it, and run the same command with
   `-install` (see [below](#start-with-the-system)).

## Start with the system

Add `-install` to the command that runs the bot:

```sh
RT_TOKEN=123456:secret RT_MASTERS=123456789 rtelegram -url /home/user/rtorrent/rpc.socket -install
```

rtelegram checks that it can reach Telegram and rTorrent, saves the settings
(the flags and `RT_*` variables it was given) to a config file only you can
read, and registers a service that runs `rtelegram -config FILE` and restarts
it if it stops. It prints where the settings and logs are, and how to restart
the service after editing the settings.

Told to stop, as for an update, the bot takes up to 7 seconds to finish what it
was asked for and to answer. What you send it while it is away it does once it is
back, for up to a day, and nothing twice.

| System | Run as yourself | Run with `sudo` |
|---|---|---|
| Linux (systemd) | A user service that starts at boot, or at login if your account may not linger | A system service that starts at boot, as the user who ran `sudo` |
| macOS | A launch agent that starts when you log in | A launch daemon that starts at boot, as the user who ran `sudo` |
| Windows | | From an administrator prompt: a service that starts with Windows and logs to `rtelegram.log` beside the settings |

Install it as the user rTorrent runs as, so that it can reach rTorrent's
socket. Running `-install` again replaces the service with the new settings.
`rtelegram -uninstall` (with `sudo` if it was installed with `sudo`) stops the
service and removes it; the settings and state files are kept. On other
systems, have the init system run `rtelegram -config FILE`.

A systemd service may not gain privileges, and a system one may not change
the system's files or kernel settings; torrent data stays reachable wherever
it is. A service installed as root without `sudo` from your account runs as
root, and the Windows service runs as LocalSystem; `-install` says so, and
how to run it as your account instead.

## Run it in Docker

The repository has a `Dockerfile` for a small image, which runs as an ordinary
user and holds nothing but the program and the certificates it checks servers
against. [`compose.example.yaml`](compose.example.yaml) runs it next to
rTorrent:

1. Get the source, with `git clone https://github.com/pyed/rtelegram` or as an
   archive, and copy `compose.example.yaml` to `compose.yaml` in it.
2. Put the bot's token in `telegram-token.txt` beside it. The container reads
   it as a secret, so it shows neither among the settings nor in
   `docker inspect`.
3. Change what the file marks: rTorrent's address, the user and group rTorrent
   runs as, your time zone, the folder with the downloads, and, once the bot
   has told you, your user ID.
4. Run `docker compose up -d --build`, and again after updating the source.

`localhost` in a container is that container, so the two need a network in
common, and rTorrent's address is the name of its container, as
`rtorrent:5000`. Whoever reaches that port can run programs as rTorrent's user:
do not publish it outside that network.

### Paths

What rTorrent calls `/downloads` can be `/volume1/downloads` where rtelegram
runs, whichever of the two is in a container. Tell rtelegram with
`-path-map /downloads=/volume1/downloads` (`RT_PATH_MAP`), with commas between
several; for each path the most specific one applies. `/get`, `/scrub`,
`/leftovers`, and `deldata` then find rTorrent's data, and leave alone what no
rule covers.
Paths you give the bot, such as `d=/downloads/tv`, are always rTorrent's.

## When something does not work

Send `/doctor`. The bot looks at what it depends on, and says what is wrong and
what to do about it:

- whether rTorrent answers, how fast, and why not; whether its version is known
  to freeze or crash; whether it keeps its torrents across restarts; and whether
  its clock is right
- whether peers can connect to rTorrent, or its port seems closed
- free disk space, torrents whose data is missing, and other errors
- whether [links to files](#links-to-files-of-any-size) lead to the bot, if they
  are on
- whether the data of a sample of the torrents is where the bot looks for it,
  and may be read and deleted by the bot
- whether the indexer answers and takes the key
- whether the bot can save its settings, and what time it takes it to be
- whether a newer release is out, for which it asks GitHub

It changes nothing. When the bot does not get as far as answering, add
`-doctor` to the command that runs it. That prints the same, and whether
Telegram takes the token, and ends, with an exit status of 1 when something is
wrong:

```sh
rtelegram -config ~/.config/rtelegram/rtelegram.conf -doctor
docker compose exec rtelegram /rtelegram -doctor
```

## Configure

`RT_MASTERS` is a comma-separated list of the numeric user IDs of the Telegram
users the bot answers. Usernames are refused, since they can be changed and
then claimed by someone else; [Set up](#set-up) shows how to find an ID.

Every setting is a flag, and can also come from the environment: `RT_` and the
flag's name in capitals, with `_` for `-`, as `RT_TOKEN` for `-token` and
`RT_LOW_DISK` for `-low-disk`. Prefer that, or a config file, for secrets,
since command-line flags are visible to other users of the machine.

- **Connection.** `-token` is the bot's token, or `-token-file` the file that
  holds it, such as a Docker secret. `-masters` are the users the bot answers.
  `-url` is rTorrent's address: an SCGI socket path, an SCGI `host:port`
  (default `localhost:5000`), or an `http://` or `https://` XML-RPC URL whose
  credentials are sent with HTTP basic authentication and hidden in logs.
  `-max-response-mib` is the largest rTorrent response the bot accepts (default
  64, enough for tens of thousands of torrents).
- **Adding torrents.** `-add-stopped` adds torrents without starting them.
  `-download-root` is the rTorrent directory that upload captions may choose
  download directories under; without it, they must be inside rTorrent's
  default directory.
- **Files on disk.** `-data-root` is the directory, on the machine rtelegram
  runs on, beneath which `get` and `link` give you files, `scrub` reads them to
  find damage, `deldata` deletes them, and `leftovers` looks for those no torrent
  uses. When rTorrent runs on the same
  machine (its address is a socket or a loopback address such as
  `localhost:5000`), it defaults to rTorrent's download directory; for an
  rTorrent elsewhere, or in a container, set it to where that data is on this
  machine, if anywhere, and `-path-map` if rTorrent has it under another path
  (see [Paths](#paths)). `-data-root off` turns all of that off. The log says
  which applies at startup; when rTorrent is not answering yet, they stay off
  until it says where its download directory is.
- **Links to files.** `-link-url` is the address at which your devices reach the
  bot, such as `http://192.168.1.10:8750`; the bot then serves
  [links to files](#links-to-files-of-any-size) there. Without it, there are no
  links, and the bot listens nowhere. `-link-listen` is where to listen when that
  is not simply the port of `-link-url`, as behind a proxy.
- **Notifications.** `-watch-interval` is how often the bot checks rTorrent
  (default 30s), `-stall-after` how long a download may go without progress
  before it counts as stalled (default 30m; 0 turns it off), and `-low-disk`
  the free space below which it warns (default 5G; 0 turns it off).
- **Find and watch.** `-indexer-url` and `-indexer-key` point them at Prowlarr,
  or at a Torznab endpoint, and `-feed-interval` is how often watch rules look
  for new releases (default 15m).
- **The bot itself.** `-state` is the file where the bot keeps what it must
  remember: sort orders, subscriptions, speed limits that end, rules, watch
  rules, digests, each day's traffic, what data was read and found damaged, the
  buttons of recent lists, and messages still to be sent. It defaults to `rtelegram/state.json` in the user's config
  directory, so a service without a home directory needs it set. `-timezone` is
  the time zone of quiet hours, digests, traffic, and the log, such as
  `Europe/Berlin`, where the system's is not yours, as in most containers.
  `-logfile` writes logs to a private file, which moves aside to `FILE.1` at
  10 MiB, as the Windows service's `rtelegram.log` does. `-no-live` stops
  follow-up edits of `head`, `tail`, `active`, and `speed` replies.
  `-doctor` checks that everything works
  (see [above](#when-something-does-not-work)), and `-version` prints the
  version without needing any other configuration.

Settings can also come from a file given with `-config FILE`, one per line and
named like the flags, as `-install` writes them:

```
token = 123456:secret
masters = 123456789
url = /home/user/rtorrent/rpc.socket
data-root = /srv/torrents
```

Flags on the command line override the file, and the file overrides the
environment.

## Commands

Lists come with a button for each torrent, ten to a page with ◀ ▶ to move
between pages. Tapping a torrent opens its card, with buttons to start or stop
it, verify it, [compare its data with its hashes](#damaged-data), label it, move
its data, announce it, remove it, list its files, refresh, and go back to the
list. Moving and removing ask first. ☰ All under a
list acts on every torrent it shows (see
[Acting on whole lists](#acting-on-whole-lists)). Only the users in
`RT_MASTERS` can use the buttons, even in groups.

The bot remembers the buttons of its last 500 messages. When it restarts, the
last 100 lists and cards go on working, while whatever asked for confirmation
has to be asked again. The buttons of notifications, `/notify`, `/limit`, and
the status message need nothing remembered, so they work however old the
message.

Commands can also name torrents by the hash prefix that lists show in angle
brackets, such as `<1c6>`, or by fewer characters, down to one, as long as no
other torrent's hash starts with them; `del` and `deldata` take at least
three, since a shorter prefix can come to name another torrent. A tap on a
prefix, or on the hash on a torrent's card, copies it. Lists show
every torrent's hash to the same length: the fewest characters that tell all
loaded torrents apart, and at least three. A few dozen torrents usually need
three, a hundred four, and a few thousand six or seven.

| Command | Alias | What it does |
|---|---|---|
| `list [tracker]` | `li` | List torrents, optionally only those whose tracker matches |
| `head [n]` / `tail [n]` | `he` / `ta` | Show the first or last n torrents (default 5) with live updates |
| `down`, `seeding`, `paused`, `checking` | `dl`, `sd`, `pa`, `ch` | List torrents in that state |
| `active` | `ac` | Show torrents currently transferring, with live updates |
| `errors` | `er` | List torrents with errors, and the error |
| `unregistered` | | List torrents their tracker deleted, with buttons that remove them all (see [Unregistered torrents](#unregistered-torrents)) |
| `labels [NAME\|-]` | | Show how many torrents each label has, and how much data, with a button for each; or list one label's torrents, or those without a label |
| `sort [rev] name\|downrate\|uprate\|size\|ratio\|age\|upload` | `so` | Set this chat's sort order |
| `trackers` | `tr` | Show how many torrents each tracker has, their data and upload, and how many have errors, with a button for each |
| `retrack OLD NEW` | | Give torrents their tracker's new address, or your new passkey (see [When a tracker moves](#when-a-tracker-moves)) |
| `search FILTER` | `se` | List the torrents that match words of their name, or terms such as `label:tv ratio>2` (see [Searching](#searching)) |
| `latest [n]` | `la` | List the n most recently added torrents |
| `add LINK... [l=LABEL] [d=DIR]` | `ad` | Add torrents from URLs, magnet links, or info-hashes. The bot confirms that rTorrent loaded and started them, and warns when one needs more space than is free |
| `info HASH...` | `in` | Show each torrent's card |
| `files HASH [WORDS]` | `fi` | List a torrent's files, or those matching WORDS, to skip, prioritize, or send |
| `get HASH [N]` | | Send a torrent's finished file, up to 50 MB (see `-data-root`) |
| `link HASH [N\|WORDS]` | | Get a link to a finished file of any size, or to all of a torrent's, for a browser or player on your network (see [Links to files of any size](#links-to-files-of-any-size)) |
| `start`, `stop`, `check` `HASH...\|all` | `st`, `sp`, `ck` | Start, stop, or verify torrents |
| `scrub [HASH...\|every SPAN\|now\|off]` | | Find damaged data, now or in the background (see [Damaged data](#damaged-data)) |
| `announce HASH...\|all` | | Contact the trackers of running torrents now, rather than when they are next due |
| `del HASH...` | | Remove torrents from rTorrent and keep their data |
| `deldata HASH [confirm]` | | Remove a torrent and its data, after asking (see below) |
| `setlabel HASH [LABEL\|-]` | | Set or remove a torrent's label, or choose one with buttons |
| `move HASH... [FOLDER]` | `mv` | Move torrents' data to another folder, where rTorrent goes on seeding it (see [Moving data](#moving-data)) |
| `rules [add NAME ACTION FILTER\|del NAME]` | | Stop, start, label, move, or remove torrents automatically (see [Rules](#rules)) |
| `leftovers` | | Find data on disk that no torrent uses (see [Leftovers](#leftovers)) |
| `stats`, `speed`, `count` | `sa`, `ss`, `co` | Show totals, current speeds, or torrents per state |
| `traffic [DAYS]` | | Show what was uploaded and downloaded each day and month (see [Traffic](#traffic)) |
| `graph [DAYS]` | | Draw each day's uploads and downloads, and the free space (see [Traffic](#traffic)) |
| `status [off]` | | Pin a status message, like ruTorrent's status bar, that stays up to date (see [Status message](#status-message)) |
| `notify [on\|off]` | | Choose which notifications this chat gets |
| `limit [down N] [up N]\|off [for SPAN\|until HH:MM]`, `limit back` | | Show or set the global speed limits, for good or for a while (see [Speed limits](#speed-limits)) |
| `quiet HH:MM-HH:MM down N [up N]\|off` | | Lower the limits every night |
| `digest HH:MM [weekly\|monthly]\|now\|off` | | Get a summary in this chat every day, week, or month |
| `find QUERY [l=LABEL] [d=DIR]` | | Search an indexer and add a result with a tap |
| `watch [add NAME [FEED] QUERY\|edit NAME CHANGES\|del NAME]` | | Add new releases from a search or an RSS feed automatically (see [Find and watch](#find-and-watch)) |
| `whoami` | | Show your user ID and this chat's ID |
| `doctor` | | Check that everything works, and say what is wrong (see [When something does not work](#when-something-does-not-work)) |
| `help`, `version` | | |

### Command menu

When the bot has no command menu, rtelegram registers its commands with
Telegram as it starts, so typing `/` in a chat lists them, and it keeps that
menu up to date as new versions change the commands. A menu with other
commands, set in BotFather, is kept. To set it yourself, send `/setcommands` to
[@BotFather](https://t.me/BotFather), choose the bot, and paste:

```text
list - List torrents; list TRACKER lists one tracker's
active - Show torrents transferring now, updating live
down - List downloading torrents
seeding - List seeding torrents
paused - List stopped torrents
checking - List torrents being verified
errors - List torrents with errors, and why
unregistered - List torrents their tracker deleted, to remove them
labels - List labels, or a label's torrents: labels [NAME]
latest - List the newest torrents: latest [N]
head - Show the first torrents, updating live: head [N]
tail - Show the last torrents, updating live: tail [N]
search - Find torrents: search WORDS, or a filter such as label:tv ratio>2 seeded>30d
info - Show torrents' cards with buttons: info HASH...
add - Add torrents from links or magnets: add LINK... [l=LABEL] [d=DIR]
find - Search the indexer and add a result: find WORDS [l=LABEL] [d=DIR]
watch - Add new releases automatically: watch add NAME [FEED] WORDS, or watch to see and change the rules
rules - Act on torrents automatically: rules add NAME tell|stop|start|label=X|move=DIR|del|deldata FILTER
files - Skip, prioritize, or send a torrent's files: files HASH [WORDS]
get - Send a finished file: get HASH [N]
link - Get a link to finished files of any size, to open or play on your network: link HASH [N or WORDS]
start - Start torrents: start HASH... or start all
stop - Stop torrents: stop HASH... or stop all
check - Have rTorrent verify torrents' data: check HASH... or check all
scrub - Find damaged data: scrub HASH..., or scrub every 90d to read all of it every so often
announce - Contact torrents' trackers now: announce HASH... or announce all
del - Remove torrents and keep their data: del HASH...
deldata - Remove a torrent and delete its data: deldata HASH
setlabel - Label a torrent: setlabel HASH LABEL, or setlabel HASH - to remove it
move - Move torrents' data to another folder: move HASH... FOLDER, or move HASH to choose one
speed - Show current speeds, updating live
limit - Show or set speed limits: limit down 5M up 1M, limit off, or for a while: limit down 2M for 2h
quiet - Lower speed limits at night: quiet 01:00-07:00 down 1M up 500K, or quiet off
stats - Show transfer totals and rTorrent settings
status - Pin a status message that stays up to date: status [off]
count - Count torrents in each state
traffic - Show what was uploaded and downloaded each day and month: traffic [DAYS]
graph - Draw each day's uploads and downloads, and the free space: graph [DAYS]
trackers - List trackers, and what each one's torrents add up to
retrack - Give torrents their tracker's new address or passkey: retrack OLD NEW
leftovers - Find data on disk that no torrent uses
sort - Sort lists: sort [rev] name|downrate|uprate|size|ratio|age|upload
notify - Choose this chat's notifications: notify [on|off]
digest - Get a summary every day, week, or month: digest 08:00 [weekly|monthly], digest now, or digest off
whoami - Show your Telegram user ID and this chat's ID
version - Show the rtelegram and rTorrent versions
doctor - Check that everything works, and say what is wrong
help - List the commands
```

In a private chat, links and magnets need no command: send them, or share them
from another app, and they are added, with `l=LABEL` and `d=DIR` after them if
you like.

To add a `.torrent` file, send it to the bot. In a private chat the caption can
set the download directory and label, as `d=/path` and `l=label`. A single other
word sets the label, or the directory if it contains a slash; longer notes are
ignored. The directory must be inside the download root (see `-download-root`),
and a relative one is placed under it. In a group, the file needs `/add` as its
caption. Files are limited to 16 MiB. The bot downloads the file inside the
Telegram trust boundary and passes raw bytes to rTorrent, so the bot token is
never embedded in an SCGI request. By default rTorrent refuses `.torrent` files
over some 380 KB, as big packs have; when it refuses one, the bot has it take
more until it restarts, and tries again.

The bot replies `Added:` only once the torrent appears in rTorrent, and says so
when it is already loaded. rTorrent fetches links in the background; if nothing
appears within 15 seconds, the bot reports that instead.

rTorrent does not say so when it cannot start a torrent. So the bot looks at
the torrents it started, and says which do not run, and why. The folder a
torrent is added to need not exist, for example: the bot has rTorrent make it,
inside the download root. `/start all` starts the torrents that do not run, but
for those whose data went missing, as when rTorrent started before a disk was
mounted: it would download all of it again. Once the disk is back, start them
with ☰ in `/errors`, and rTorrent finds the data.

Group commands must start with `/`, and replies to commands in forum topics stay
in the same topic. `/start` without torrents named, as Telegram sends it when
someone opens a chat with the bot, shows the list of commands.

rTorrent changes torrents one by one, so acting on many can fail for some. The
bot says which torrents rTorrent refused, or how many it did not confirm, as
when the connection drops halfway; look at the list before trying those again.

Replies longer than three messages arrive as a text file. When Telegram limits
how fast the bot may send, the bot waits as long as Telegram asks and retries.
When Telegram answers with a server error, or the connection drops, it tries
a few more times over several seconds. Notifications, and what rules say, wait
longer: see [Notifications](#notifications).

Each chat's commands are answered in order, and chats side by side, so a
command waiting for a busy rTorrent holds up only its own chat. One that takes
more than a second shows the bot typing.

## Searching

`/search` lists the torrents that match every term: words, which their names
must contain, and terms about the rest.

| Term | What it finds |
|---|---|
| `label:tv` | Torrents with that label; `label:-` those without one |
| `tracker:example.org`, `folder:/downloads/tv`, `message:timeout` | Torrents whose tracker, folder, or error contains that |
| `is:seeding` | Torrents that are `downloading`, `seeding`, `complete` (finished, and stopped), `stopped`, `checking`, `error`, `active` (transferring now), `finished`, `unfinished`, `private`, or `unregistered` |
| `ratio>2`, `size<700M`, `left>0`, `uploaded>=50G`, `upspeed>1M`, `downspeed<10K` | Torrents by their numbers |
| `age>30d`, `seeded<12h` | Torrents added, or finished, that long ago, in `m`, `h`, `d`, `w`, or `y` |
| `sort:-size`, `limit:10` | The ten largest; sort by what `/sort` takes, with `-` for the largest first |

`-` before a term means not, `|` separates alternatives, and quotes keep words
together:

```
/search label:movies|tv -tracker:example.org ratio>=2 seeded>30d sort:-upload
/search "season 1" -1080p|2160p
```

A term the bot does not know is an error rather than a word, unless it is in
quotes, as `"re:zero"`. What is not known of a torrent chooses it neither way:
one that never finished matches neither `seeded>30d` nor `-seeded>30d`. While a
torrent is checked or incomplete, its ratio counts against its whole size.

### Search as you type

Start a message with `@` and the bot's name, followed by what you would give
`/search`, and Telegram lists the torrents that match while you type, the newest
first:

```
@yourbot is:downloading ubu
```

Tap one, and the bot shows its card. Telegram has this off for new bots: send
`/search` by itself, and tap 🔎 Turn on search as you type. It works in the chat
with the bot and in groups the bot is in. Only the bot's masters get results.

## Files

`/files HASH`, or 📂 Files on a torrent's card, lists the torrent's files, ten
to a page, with their size and progress, and a numbered button for each: ✅
downloads, ⭐ downloads first, ⬜ is skipped. Tap a number to open that file,
choose ⬜ Skip, ✅ Download, or ⭐ First, and send it if it can be sent.
⬜ Skip all and ✅ Download all change every file at once, and ⏮ ⏭ jump to the
first and last pages.

`/files HASH WORDS` lists only the files whose paths contain every word, and
its buttons become ⬜ Skip these and ✅ Download these. To take a few files from
a large pack, tap ⬜ Skip all, then `/files HASH golf` and ✅ Download these.

When rtelegram can reach rTorrent's data (see `-data-root`), finished files up
to 50 MB (Telegram's limit for bots) that are inside `-data-root` are marked
📥, and their cards have a 📥 Send button; other cards say why a file cannot
be sent. `/get HASH N` sends file N directly; a single-file torrent
needs no N. Files are read only from inside `-data-root`, and symbolic links
cannot lead outside it. They go one at a time in the background, so the bot
goes on answering, and each may take up to 15 minutes on a slow uplink.

### Links to files of any size

The bot can also give links to finished files, which open in a browser or play
in VLC, Kodi, and the like straight from the NAS, however large they are. Turn
that on by saying where your devices reach the bot:

```
link-url = http://192.168.1.10:8750
```

That is the address of the machine the bot runs on and a free port, on which it
then listens. Use an IPv4 address, or a name with a dot in it such as
`nas.local`: Telegram makes no link of others. A container has to publish the
port, and a firewall to let it through; `/doctor` checks that links lead to the
bot.

`/link HASH`, or 🔗 Link on a torrent's card, answers with a link to a page of
the torrent's finished files, and one to a playlist of its videos and music, in
order. `/link HASH season 2` takes only the files whose paths have those words,
as does 🔗 under a filtered `/files` list, and `/link HASH N`, or 🔗 Link on a
file's card, links to file N alone. When a file is too large for `/get`, the
answer has a link to it instead. Players can skip about in a video, and go on
where they stopped.

Links need `-data-root`, as `/get` does, and lead to nothing else than the
finished files of the torrent they were made for. Each has a secret in it that
cannot be guessed, but whoever has the link can use it, and `http://` crosses
the network readably, so this is for your own network or a VPN such as WireGuard
or Tailscale. A link works for a week from when it was last asked for, or until
the bot restarts.

To have links on the internet, put a proxy with `https://` in front, set
`-link-url` to its address, and `-link-listen` to where the bot listens for it,
such as `127.0.0.1:8750`.

## Labels

rtelegram shows and sets the labels ruTorrent shows. ruTorrent keeps a
torrent's label in rTorrent's `d.custom1`, percent-encoded, and rtelegram reads
and writes labels the same way, so both always agree. A torrent's card shows
its label, and 🏷 Label offers the labels in use, the most used first, and
✖ No label; for a new label, reply to that message with it. `/setlabel HASH
LABEL` sets a label directly, `/setlabel HASH -` removes it, and `/setlabel
HASH` shows the choices.

`/labels` counts the torrents with each label, with a button for each that
lists them; `/labels NAME` lists one label's torrents, ignoring case, and
`/labels -` those without a label. Labels given when adding, in a `.torrent`
file's caption or a watch rule, are stored the way ruTorrent stores them.
Digests count what finished and what was added per label.

## Moving data

`/move HASH... FOLDER` moves torrents' data to another folder, and rTorrent goes
on seeding it from there. The folder is inside the download root (see
`-download-root`), such as `movies` or `"tv shows/new"`, and is made if it is
missing. `/move HASH` offers the folders where torrents have data, and so does
📁 Move on a torrent's card, or under ☰ for all torrents of a list. For another
folder, reply to that message with it. The bot says what goes from where to
where, and asks first.

rTorrent moves the data itself, by renaming it. That takes a moment, however
much there is, needs no checking of the data afterwards, and works wherever the
bot runs. It never copies, so it refuses a folder on another file system, such as
another volume of a container, and it never overwrites. Torrents that run stop
for that moment, and for up to 5 seconds before it, so that their trackers count
what they uploaded. When something goes wrong, the data and the torrents stay as
they were, and the bot says why.

Torrents that have the same data, as cross-seeds do, move together. Data stays
where it is when only a part of it is another torrent's, or when its folder is
not named after the torrent, and so may hold other files, or while rTorrent
checks it.

A [rule](#rules) can sort what finishes into folders.

## Rules

A rule acts by itself on the torrents that match a filter, written as
[`/search`](#searching) takes it:

```
/rules add enough tell is:private ratio>1 seeded>14d
/rules add done stop is:seeding ratio>2 seeded>30d
/rules add linux label=iso tracker:linux.example
/rules add films move=movies label:film is:finished
/rules add gone del is:unregistered
/rules add rotate deldata max=5 label:tv ratio>3 seeded>90d
/rules add room deldata keep=200G is:seeding seeded>30d -label:keep
```

After its name comes what it does: `tell`, `stop`, `start`, `label=NAME`
(`label=-` removes labels), `move=FOLDER`, which
[moves their data](#moving-data), `del`, or `deldata`, which removes torrents
with their data.
The bot answers with the torrents the rule would act on now, and does nothing
until you tap ✅ Turn on. Then the rule acts on those, and every 15 minutes on
torrents that come to match, and says what it did in the chat that added it.
`/rules` lists the rules. Tap one to see what it would do now, to pause it, to
mute it, so that it only says what went wrong, or to delete it.

A rule with `tell` only tells you of torrents, such as those that have seeded
for as long as their tracker asks. It leaves out what matches when you turn it
on, and tells you of each other torrent once, when two checks in a row found it.
It does so again only after the torrent has not matched for a day, since a speed
or an error comes and goes.

Rules that remove torrents take care, since nobody is watching:

- After it is turned on, a rule removes a torrent only once two checks in a row
  found it, with no restart of rTorrent between them.
- It removes at most 25 torrents a day, or as many as `max=` says. When more
  match than are left for the day, it removes none, and tells you, with a
  button that lists them. (One that [keeps space free](#keeping-space-free)
  removes up to that many.)
- `deldata` works as it does by hand (see
  [Acting on whole lists](#acting-on-whole-lists)): torrents that share their
  data with one that stays are kept, and nothing goes while the place of some
  torrent's data is unknown.

### Keeping space free

`deldata keep=200G` removes torrents only while less than 200 GiB is free on
the disk with their data, and no more of them than it takes: those added the
longest ago first, or in the order that `sort:` gives, such as `sort:-size` for
the largest first, or `sort:upload` for those that were uploaded least. The
filter says which torrents may go at all. Leave room for what downloads take in
half an hour, as the rule looks every 15 minutes.

It removes only what frees space:

- Torrents that share their data go together, or not at all.
- A torrent stays whose files have other names on the disk, such as hard links
  that Sonarr or Radarr made in a media library, since deleting one name frees
  nothing. Cross-seeds that are hard links of each other go together.
- After the first 2 GiB, the rule looks whether there is more space. If not,
  as where btrfs or ZFS snapshots keep what is deleted, it pauses itself, and
  says so.
- Torrents that are downloading stay.

It leaves torrents on a disk smaller than what it keeps free. When it is short
of space and nothing may go, it says so once, and why.

### What rules leave alone

A rule that moves data leaves what is in its folder already, or in one inside
it. It moves each torrent once: one that you, or another rule, take elsewhere
afterwards stays there. What cannot move it tells you once, and it tries again
after an hour, and then less and less often.

When something undoes each time what a rule does to a torrent, such as another
rule, a ratio group in `rtorrent.rc`, or another program, the rule leaves that
torrent alone for a day after the third time, and tells you.

No rule touches a torrent that rTorrent is checking, and one that starts
torrents leaves those that rTorrent stopped for an error, such as a full disk
or missing data. Errors come and go with tracker outages, so to remove what a
tracker deleted, use `is:unregistered`, not `is:error`.

## Acting on whole lists

A list of two or more torrents ends with ☰ All, which starts, stops, verifies,
[scrubs](#damaged-data), labels, [moves](#moving-data), announces, or removes
every torrent the list shows, with or without their data.
Each asks first, naming the torrents and how many there are. It then acts only
on the torrents the list showed when ☰ was tapped that it still shows: a
torrent that joined the list meanwhile is never touched, and the outcome says
how many left it. The list of every torrent (`/list` without a tracker) offers
neither moving nor removing, so a few taps can never remove the whole library,
nor scrubbing, which would take days; lists of a tracker, a label, a search, or
a state do.

Removing with data keeps the safeguards of `deldata` for every torrent: data
is deleted only beneath `-data-root`, never through a symbolic link, and never
while another torrent uses it. A torrent whose data overlaps that of a torrent
that stays loaded, such as the same files seeded on two trackers, is kept with
its data, unless both are being removed. So is a torrent with no data where
rTorrent says it is; remove it without its data instead. Nothing is removed
while rTorrent has not said where some torrent's data is. rtelegram removes
the torrents from rTorrent first, checks which are gone, and only then deletes
their data, one action at a time. The outcome lists what was removed, and what
was kept and why.

Only a torrent's own files are deleted: the file of a single-file torrent, or
the files rTorrent lists for a multi-file torrent, and then the folders that
leaves empty, the torrent's folder included. A torrent added without a folder
of its own (ruTorrent's "Don't add torrent's name to path") keeps its files in
a folder it shares; anything else there stays, and the outcome says how many
files stayed. A torrent whose files rTorrent cannot list stays loaded.

## Unregistered torrents

When a private tracker deletes a torrent, or replaces it with a better
release, it refuses the torrent's announces with a reason such as
`Unregistered torrent`, and rTorrent shows that as the torrent's error.
`/unregistered` lists these torrents, with 🗑 Remove all and, with
`-data-root`, 💣 Remove all + data, which ask first and work as described in
[Acting on whole lists](#acting-on-whole-lists).

Only refusals saying the tracker no longer has the torrent count: Gazelle's and
Ocelot's `Unregistered torrent`, XBT's `Torrent not registered with this
tracker`, UNIT3D's `InfoHash not found.` and `Torrent has been deleted.`, and
the like. A tracker that is down or times out never counts, nor does a refusal
about the account, the client, or the tracker itself, such as an invalid
passkey, a banned client, or maintenance. Only private torrents count: public
torrents often list trackers that refuse every torrent they were not told
about, and find peers elsewhere. So do only torrents with one tracker: a
torrent's error is what its last tracker to answer said, and one tracker's
refusal says nothing about the others. The errors list and error notifications
have a 🧹 button that lists unregistered torrents, digests count them, and
their cards say so. A [rule](#rules) can remove them for you.

## When a tracker moves

When a tracker moves to another domain, or gives you another passkey, torrents go
on asking at the old address. `/retrack OLD NEW` gives them the new one:

```text
/retrack tracker.old.org tracker.new.org
/retrack tracker.old.org https://tracker.new.org:8443
/retrack tracker.old.org https://tracker.new.org/NEW-PASSKEY/announce
```

`OLD` is the tracker's host, as `/trackers` shows it. `NEW` is its new host, and
all that follows the host in a torrent's address, such as the passkey, stays as
it is. With `https://` or the like before the host, that changes too. A whole
address takes the place of each torrent's address.

The bot says which torrents that is about, and asks first. Then one of them that
runs tries the new address. If the tracker there takes it, the others follow. If
not, that one gets its old address back, and the bot says what the tracker has
against it. Torrents are not added again, so they keep running, and keep their
upload totals and dates. Rules that name the old tracker, as in
`-tracker:tracker.old.org`, name the new one as well from then on.

rTorrent has no command for this. The bot has it add the new address, disable the
old one, and change the torrent's file in its session, so that the change outlasts
restarts, wherever the bot runs.

Since a passkey is a secret, the bot's messages and its log show no more of an
address than the host. Your own message with a new passkey stays in the chat until
you delete it.

## Leftovers

`del` leaves data on disk, and so do other programs. `/leftovers` looks inside
`-data-root`, in the folders where torrents keep their data, and lists the
files and folders there that no torrent uses, the largest first. It deletes
nothing: what it finds may be yours, or another program's.

It leaves out hidden files, what a NAS keeps for itself (such as `@eaDir` and
`#recycle`), rTorrent's session, symbolic links, empty folders, and hard links
to a torrent's file beside it. It says what it could not tell: when rTorrent
has not said where some torrents' data is, and which folders hold torrents'
files right beside others, since there it cannot know whose a file is. On a
large library this can take minutes; the bot goes on answering meanwhile.

## Find and watch

With an indexer configured, `/find QUERY` searches it and shows the eight
results with the most seeders as buttons; tap one to add it, with the label and
directory given as `l=LABEL` and `d=DIR`. `-indexer-url` is one of:

- Prowlarr's address, such as `http://prowlarr:9696`, to search all of its
  torrent trackers at once
- a Torznab endpoint, such as that of one of Prowlarr's trackers
  (`http://prowlarr:9696/1/api`), or all of Jackett's
  (`http://jackett:9117/api/v2.0/indexers/all/results/torznab/api`)

Its API key goes in `RT_INDEXER_KEY`. Magnet links go to rTorrent directly; the
bot downloads `.torrent` files from the indexer itself, so the key never reaches
rTorrent. Adds are confirmed as with `add`.

`/watch add NAME QUERY` adds new releases for a search as they appear, checking
every `-feed-interval`. Releases already there when the rule is made are
skipped; the reply shows which of them the rule would have taken, with buttons
that add them anyway. At most five are added per check, those with the most
seeders first, and each is announced in the chat that made the rule. A release
that several trackers have by the same name is added once. After the query can
come:

- `not=cam|telesync`: words, separated by `|`, that a release's title must not
  have
- `min=1G`, `max=8G`: its size
- `seeds=5`: how many seeders it must have, at least, when that is known
- `once=episode`: add each episode once, whichever of its releases comes first.
  Episodes are told by `S03E05`, `3x05`, or a date in the title
- `l=LABEL`, `d=DIR`: the label and directory it gets
- `once`, last: stop watching once a release was added

```
/watch add show some show s03 1080p not=hdr|dv max=4G seeds=3 once=episode l=tv
/watch add film some film 2026 2160p l=movies once
```

A release that cannot be added, as while its tracker is down, is tried again at
the next checks, after newer ones, and given up after eight, which the bot
tells you. While rTorrent does not answer, releases wait for it.

`/watch` lists the rules, with how many releases each added. Tap one to pause or
delete it, or to see what it finds now: the releases it looks for, which of them
are new, and some that it passes over, and why. `/watch edit NAME` changes a
rule; send only what is to be different. An option set to `-` goes:

```
/watch edit show max=8G not=-
/watch edit show some show s04 2160p
```

What a changed rule newly looks for is skipped if it is there already, as when a
rule is made, and so is what another indexer has when `-indexer-url` leads to
it.

### RSS feeds

Without an indexer, or beside one, a rule can follow the RSS or Atom feed of a
tracker. Give its address before the words:

```
/watch add show https://tracker.example/rss?passkey=… some show s03 1080p l=tv
/watch add mine https://tracker.example/bookmarks.rss?passkey=… l=mine
```

The words are then what a release's title must have, whole and in any order:
`1080p|2160p` is either, `-hdr` is one it must not have, `"web dl"` is the two
next to each other, and a season such as `s03` stands for its episodes, too.
Without words, the rule adds all that appears in the feed.

The feed must be one for programs, whose links lead to `.torrent` files or are
magnet links; the bot tries one when the rule is made, and says so if it leads
to a web page. Where a feed does not say how large its releases are, the bot
goes by the `.torrent` files. Rules that follow the same feed share one request
for it each `-feed-interval`, so a rule for each show is no more work for the
tracker than one for all.

The address often has your key in it. The bot keeps it in its `-state` file, and
shows and logs only the host. When a feed, or the indexer, has failed for a day,
as after a key changed, the bot says so in the chats whose rules follow it.
`/watch edit NAME https://…` gives a rule another address, and keeps its words
and what it has seen.

## Speed limits

`/limit` shows rTorrent's global download and upload limits with buttons for
common values. `/limit down 5M up 1M` sets them (either half can be left
out), and `/limit off` removes them. Rates are per second, in binary units.

To change a limit only for a while, say how long, or until when:

```
/limit down 2M for 2h
/limit off until 18:00
```

After that, what was there before comes back by itself. The buttons do the same
once you tap **for 1h**, **for 3h**, or **for 8h**, and ↩ Go back now ends it
early, as does `/limit back`. A limit set without a time is for good, and ends
one that was set for a while.

`/quiet 23:00-07:00 down 2M` lowers the download limit between those times every
day, for example while others at home are streaming, and
`/quiet 23:00-07:00 down 2M up 512K` both limits. A direction without a limit is
left alone. When quiet hours end, the limits go back to what they were. A
`/limit` during quiet hours stands in place of theirs until they end, and stays
after them unless it was for a while. Windows can cross midnight, and times are
in the bot's time zone.

Both survive a restart of the bot. When rTorrent restarts it goes back to the
limits in `rtorrent.rc`, so the bot applies those of quiet hours, or set for a
while, again. The bot checks the process ID, transfer totals, and when
rTorrent loaded up to two torrents. In a container that reuses the ID,
an idle restart with no torrents in common can go unnoticed. Removing and
adding all the sampled torrents again can look like a restart.
`/quiet` shows the schedule and `/quiet off` removes it, once the normal
limits are back.

## Status message

`/status` sends a message like ruTorrent's status bar, pins it without a
notification, and keeps it up to date every minute; 🔄 Refresh updates it at
once.

```
📊 rTorrent status
↓ 2.3 MiB/s · limit 10.0 MiB/s · 12.4 GiB this session
↑ 8.1 MiB/s · no limit · 210.5 GiB this session
Torrents: 3104 · 3 downloading · 41 uploading · 152 with errors
Peers: 58 in, 22 out · port 6890 open ✅
Free space: 1.2 TiB
Updated 14:05
```

It shows the speeds and global limits, what rTorrent transferred since it
started (its own totals, which include protocol messages, as ruTorrent shows
them), how many torrents are downloading, uploading, or have errors, and peer
connections. Peers can connect in only through rTorrent's port, so one that
did shows the port is reachable (✅). With peers connected out but none in,
the port may be closed (⚠️), as when a router does not forward it. Free space
is where rTorrent saves data. During quiet hours, or while a limit was set for a
while, the message says until when, and when rTorrent stops answering, it says
so.

Its buttons send the downloads, the active torrents, those with errors, and the
speed limits, and bring it up to date at once.

A chat has one status message: `/status` again replaces it, and `/status off`
stops updating it and unpins it. In a group, the bot needs the right to pin
messages; without it, the message still stays up to date. The bot remembers
the message across restarts, and stops when someone deletes it.

## Notifications

Send `/notify` in any chat, private or group, to choose what the bot tells it
about. Each is a button to turn on or off:

- **Completed downloads**, with a button to open the torrent's card.
- **New errors**, such as a tracker rejecting a torrent, or a full disk, with
  what to do about it. A message about several errors that include unregistered
  torrents has a 🧹 button that lists them, to remove them (see
  [Unregistered torrents](#unregistered-torrents)).
- **Stalled downloads**, when a download makes no progress for `-stall-after`.
- **Low disk space**, when free space where rTorrent saves data drops below
  `-low-disk`. The bot warns again only after space recovers. rTorrent stops
  downloads when a disk is all but full, and does not start them again; once
  there is space, the bot says which, with a button that starts them.
- **rTorrent down or restarted**: when rTorrent has not answered for a minute,
  and whether it may have frozen, as some versions do; when it answers again and
  after how long; and when it restarted, which the bot tells from its process
  ID, or, in a container where a restarted rTorrent can get the ID it had, from
  its session totals starting over, even between two checks. The bot starts
  while rTorrent is down, as after a reboot that starts rTorrent later, so it
  can say so.

For anything else, make a [rule](#rules) with `tell`, which tells you of
torrents that come to match a filter.

`/notify on` and `/notify off` turn everything on or off at once. In a group
with topics, notifications go to the topic `/notify` was sent from.

When more than three things of a kind happen at once, such as a batch of
downloads finishing together, they come in one message. Errors are grouped by
tracker and message: once some are announced, new ones with the same tracker
and message wait an hour, then come together unless they have cleared, and
the wait doubles, up to a day, while they keep coming. So a tracker that
fails for every torrent makes one message, not one per torrent.

What the bot says on its own, such as notifications and what rules and watch
rules did, waits while Telegram cannot be reached: it is sent, in order, once
Telegram answers again, up to a day later, even if the bot restarts meanwhile.

The bot checks rTorrent itself every `-watch-interval`, so nothing needs to be
added to `rtorrent.rc`. Torrents that finish while the bot is offline are
announced when it starts again. Subscriptions are kept in the `-state` file. A
chat that blocks or removes the bot, or no longer exists, is unsubscribed.
When a group becomes a supergroup, which changes its ID, its notifications,
digest, and watch rules follow it, and when their forum topic is deleted, they
go to the group itself.

## Digests

`/digest 08:00` sends this chat a summary every day at that time,
`/digest 08:00 weekly` every Monday, and `/digest 08:00 monthly` on the 1st of
each month. Each covers the time since the previous digest:

```
📰 Daily digest, Fri 2 Oct
Since Thu 1 Oct 08:00

Completed: 2 (Movies 1, TV 1)
Added: 3 (TV 2, no label 1)

Uploaded: 48.2 GiB
Downloaded: 9.7 GiB

Torrents: 2887 seeding, 166 with errors
Errors:
• tracker.example, 150 torrents: Tracker: [Failure reason "Unregistered torrent"]
• other.example, 16 torrents: Tracker: [Timeout was reached]
Unregistered: 150, which /unregistered removes

Free space: 1.2 TiB
```

Torrents with errors are grouped by tracker and message. Torrents count as
added when they first started, which rTorrent remembers across restarts, and
what finished and was added is counted per label when torrents have labels.
Uploaded and Downloaded count torrent data only, from each torrent's own
totals. rTorrent's global totals, which `/stats` shows, also count the
protocol messages exchanged with peers: a large library that only seeds
receives hundreds of megabytes of those a day. Traffic while the bot is not
running counts too, as long as rTorrent keeps the same torrents meanwhile.

When the disk is filling up, the digest says when it is full (see
[Traffic](#traffic)), and its button sends a graph.

`/digest now` shows the digest so far without resetting it, `/digest off`
stops it, and `/digest` shows when it comes. A digest missed while the bot was
offline comes as soon as it is back, once, and in a group it goes to the topic
`/digest` was sent from. A digest Telegram refuses, as when the bot lacks the
right to post in a group, is not retried; the next one covers its time too.

## Traffic

`/traffic` shows what torrents uploaded and downloaded on each of the last seven
days, `/traffic 30` on each of the last thirty, and what each month came to:

```
📈 Traffic, counted since 1 Oct 2026
Sun 4 Oct ▓▓▓▓▓░░░░░ ↑ 3.0 GiB ↓ 0 B
Sat 3 Oct: not counted
Fri 2 Oct ▓▓▓▓▓▓▓▓▓▓ ↑ 4.0 GiB ↓ 2.0 GiB
Thu 1 Oct ▓▓░░░░░░░░ ↑ 1.0 GiB ↓ 0 B

In these 3 days: ↑ 8.0 GiB ↓ 2.0 GiB
A day: ↑ 2.7 GiB ↓ 682.7 MiB

October 2026: ↑ 8.0 GiB ↓ 2.0 GiB

Free space: 512.0 GiB. At the pace of the last 14 days, the disk is full in about 36 days.
```

It counts torrent data, as digests do, with or without a digest, and remembers
400 days. A day on which the bot did not run is shown as not counted: what was
transferred then is part of the day it ran again, as long as rTorrent kept the
same torrents meanwhile.

`/graph` draws the last 30 days, or as many as you say, `/graph 60`. Buttons
under the picture change it to other times; beyond 92 days, each column is a
week.

<img src="graph.png" width="400" alt="A graph of 30 days: uploads as columns up, downloads as columns down, and below them the free space as a line that falls" />

How much space was free each day, and when the disk is full, the bot can tell
where it sees the data, with [`-data-root`](#configure). It says when only while
the disk is filling up, going by the last 14 days, or by the days since you made
room, and if that is within 90 days. With a rule that
[keeps space free](#keeping-space-free), it does not.

## Damaged data

Disks lose data without saying so, and programs that tag or sort files change
what you seed. Neither shows until a peer gets a wrong piece.
`/scrub HASH...`, or 🧽 Scrub on a torrent's card or under ☰ All, reads the data
of torrents and compares it with the hashes in their `.torrent` files, which
rTorrent keeps. It says which files are damaged, missing, or cut short, and
which the disk cannot read.

`/scrub` turns that on for all finished torrents, once in 30, 90, or 180 days,
or as often as you say, as `/scrub every 60d`. The bot then reads a share each
night from 3:00. It rests three times as long as it reads, and on Linux it gets
the disk only when nothing else wants it. It tells you of damage when it finds
some, and sums up when it has read everything. `/scrub` shows how far it is,
`/scrub now` reads the rest without waiting for the night, and `/scrub off`
ends it.

`/check` has rTorrent verify a torrent instead. rTorrent does not seed the
torrent meanwhile, and it ends when a disk fails to read, which is just when you
want to know. The bot goes on, says which files are lost, and tells you to look
after the disk. It reads a piece that comes out wrong once more: when the piece
is right then, memory, a cable, or the disk may be about to fail, and it says
so.

🔧 Repair has rTorrent check the torrent and download again what is wrong, which
takes someone else who seeds it, and undoes changes of your own. In the end the
bot reads the data again, and says whether it is right.

This needs `-data-root`, where reading is enough. When a folder is empty that
should hold data, the bot takes its disk for not mounted, and says that rather
than call the data damaged.

## Deleting data

`deldata HASH` asks for confirmation with buttons, and `deldata HASH confirm`
deletes straight away. Either is intentionally stricter than ordinary deletion.
It works only beneath `-data-root`, rejects roots, parents, symlink targets,
and paths that overlap another loaded torrent, and refuses whenever rTorrent
has not reported where another torrent keeps its data. That is `d.directory`,
with the name of the file for a torrent of one file: `d.base_path` is empty until
rTorrent opens a torrent, and out of date after its directory changed. It removes
the torrent from rTorrent, checks the list again,
and only then deletes the torrent's own files, as removing a whole list does
(see [Acting on whole lists](#acting-on-whole-lists)), and says what it kept
and why.

However a torrent is removed, the bot stops it first and gives rTorrent up to 5
seconds to tell its trackers. They then count all that it uploaded, which
rTorrent 0.16 otherwise does not tell them. Up to 0.16.18 it can even crash when
a torrent is removed while it runs, and `/doctor` says so when yours is one of
those.

## Upgrading

### Upgrading to 3.3.0

- `/search` reads what has a `:`, `<`, `>`, or `=` in it as a term, and `-`
  before a word as not. Put it in quotes to look for it in names.
- `RT_` variables now set every setting, not just the five they did. One set
  for something else, such as `RT_STATE`, takes effect.
- In a private chat, a message that starts with a link adds it.
- `/start all` leaves torrents whose data is missing, and says how to start
  them.
- To go back to 3.2.0, keep a copy of the `-state` file: 3.2.0 reads the new one,
  but forgets rules and whatever else it does not know.

### Upgrading to v3

- Install from `github.com/pyed/rtelegram/v3`.
- `-completed-torrents-logfile` and `-notify-chat-id` are gone. Send
  `/notify` in the chat that should hear about completed downloads; the
  `rtorrent.rc` line that logged completions is no longer needed.
- From 3.0.1, `RT_MASTERS` takes only numeric user IDs; usernames are refused.
  [Set up](#set-up) shows how to find yours.
- Settings are kept in the `-state` file. Make sure its directory is writable,
  or set `-state` (for example, for a service with no home directory).
- `info` sends a card with buttons instead of editing itself for a while, and
  lists of more than ten torrents come in pages.
- `deldata HASH` now asks for confirmation; `deldata HASH confirm` still
  deletes straight away.

From v1, also:

- Torrents are referenced by hash prefix, not by their position in a list.
- `RT_MASTERS` takes numeric user IDs, not usernames.
- `deldata` works only beneath `-data-root`.
- In groups, commands must start with `/`, and torrent files need an `/add`
  caption.

## Security

rTorrent's RPC interface has no authentication and should never be exposed to an
untrusted network. Use a permission-protected local socket where possible: an
SCGI port, even `localhost:5000`, lets every user of the machine run programs
as rTorrent's user, and the log says so at startup, as it does when a password
or the indexer key would cross the network over plain `http://`. Follow
rTorrent's
[official XML-RPC security guidance](https://github.com/rakshasa/rtorrent-doc/blob/master/RPC-Setup-XMLRPC.md).
Treat the Telegram token, the authorized user list, the indexer key, the
`-config` and `-state` files (which the bot writes with private permissions, and
the second of which has the addresses of the feeds that rules follow),
and `-data-root` as security-sensitive configuration. Prefer environment
variables or a config file to flags for secrets, since other users of the
machine can see a program's flags. Anyone in `RT_MASTERS` can add torrents, move
data inside the download root, and, with `-data-root`, delete data and read files
beneath it. With `-link-url`, whoever has one of the
[links the bot gave out](#links-to-files-of-any-size) can read the finished files
of its torrent for a week; the bot answers nothing else on that port.

## Development and release order

The parent workspace contains both repositories and binds them with `go.work`:

```sh
go test ./rtapi/... ./rtelegram/...
```

Each repository remains independently testable with `GOWORK=off`. When
rtelegram uses an `rtapi` change that has not been released yet, the workspace
build passes but the standalone build fails until that change is published.
Before tagging a new `rtelegram` release, tag `rtapi`, update the `rtapi`
requirement in `rtelegram/go.mod`, run `go mod tidy`, and repeat both standalone
and workspace checks. The release configuration builds with `GOWORK=off` so a
release can never silently use an unpublished sibling checkout.
