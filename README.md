# APAsynchronously

One place to organise and start your [Archipelago](https://archipelago.gg) async slots on Windows.

- Groups slots by async, so slots with the same name in different asyncs never get mixed up.
- **Launch game** opens the slot's patch, the same as "Open Patch" in the Archipelago Launcher.
- **Launch tracker** opens [PopTracker](https://poptracker.github.io) with the right pack, connected to the slot, without starting the game. You choose the pack once per game, from a list that shows each installed version.
- Opens [Autopelago](https://autopelago.app) already connected to the slot, so there is nothing to type in. To use your own speed, colours and chat settings, choose **More**, then **Change game**, and paste a link copied from Autopelago.
- Copies a room's address when you click it, ready to paste into a game client.
- Wakes the room if it is asleep, and updates the patch if the room has a new port.
- Adds the slots you've claimed from a [CheeseTracker](https://cheesetrackers.theincrediblewheelofchee.se) link, with checks, last activity and the current port.
- Marks a slot BK or not BK on CheeseTracker from its **More** menu, and presses **Still BK** there while it is BK. No API key needed.
- Downloads a slot's patch from the room if the room offers one.
- Keeps your own async names, notes and done marks.
- Has a day and a night look. It matches Windows until you choose one with the button at the top or in Settings.

## Installing

Download the zip from the latest [release](https://github.com/MikeLydeamore/apasynchronously/releases), extract it and run `APAsynchronously.exe`. The app isn't signed, so if Windows warns you, choose **More info**, then **Run anyway**.

The app looks for a new version once a day when you open it. If there is one, **Update** appears at the top. Choose it, and the app downloads the new version, restarts and carries on in the same window. Launches in progress finish first. If the new version can't start, the old one is put back.

## Adding slots

- **Patch files:** anything in your Archipelago `output` folder shows up. You can also drop a patch onto the window, which copies it there.
- **CheeseTracker:** choose **From CheeseTracker**, then paste the link and the Discord name you claim slots with. If a host sent you patches separately, the app asks you to confirm which async they belong to.
- **By hand:** for games without either. The first launch asks which program, shortcut or Steam link starts the game.

Some games also need an Archipelago client running beside them. **Launch game** opens both, and gives you the slot name and address to paste into the client. Kingdom Hearts and Kingdom Hearts 2 are set up for this, so for those choose the OpenKH Mod Manager as the program. Starcraft 2 only needs its client, so there is nothing to choose, and it connects by itself. For other games, fill in the client on the first launch or under **More**, then **Change game**.

## Rooms with a password

Most rooms don't have one. If yours does, choose **Options**, then **Room password** on its async. It is used for Archipelago clients that **Launch game** opens beside a game, PopTracker and Autopelago. Games that start from a patch ask for it themselves.

Your data, including any room passwords as plain text, is kept in `%APPDATA%\APAsynchronously\data.json`.

## Requests to servers

Nothing runs in the background. Starting the app, refreshing it and leaving it open never contact Archipelago or CheeseTracker.

- **Launching a slot** asks its room for the current port once. The answer is reused for two minutes for every slot in that room.
- **A sleeping room** gets one visit to its page, which wakes it, then up to three more checks over 20 seconds.
- **A missing patch** is downloaded once and kept.
- **CheeseTracker** is read once each time you add or update an async from it. **Still BK**, **Mark BK** and **Mark not BK** each read it once, so nothing else on the slot is overwritten, then send one update.
- **GitHub** is asked for the latest version at most once a day, unless you choose **Check for updates** in Settings.

## Building

Needs [Go](https://go.dev) 1.22 or newer.

```
go test ./...
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-H windowsgui -s -w" -o APAsynchronously.exe .
```

The icon is `icon.ico`. Go puts it in the program from `icon_windows_amd64.syso`, so after changing it, run `go run github.com/akavel/rsrc@v0.10.2 -ico icon.ico -arch amd64 -o icon_windows_amd64.syso`.

GitHub tests and builds every push. The app from each build is under **Artifacts** on its page in the [Actions tab](https://github.com/MikeLydeamore/apasynchronously/actions).

To publish a version, [draft a release](https://github.com/MikeLydeamore/apasynchronously/releases/new) with a new tag that starts with `v`, such as `v1.0.0`. The zip is added to the release a few minutes after you publish it, and installed copies offer the update after that. Copies ignore pre-releases and tags that aren't plain version numbers. Pushing the tag with git works too.

The lettering is [Jersey 15](https://github.com/scfried/soft-type-jersey), used under the licence in `font/OFL.txt`.
