# Tiramisu

**BitTorrent engine and FUSE virtual filesystem that streams your torrents to Plex, Jellyfin and Infuse, live.**
4K HDR Dolby Vision, fully seekable, starting in under a second, even on a Raspberry Pi 4. MCP ready for Hermes, OpenClaw and Claude Code. No Real-Debrid.

[GitHub](https://github.com/MrRobotoGit/tiramisu) · [Documentation](https://github.com/MrRobotoGit/tiramisu/blob/main/docs/README.md) · [Installation → Docker](https://github.com/MrRobotoGit/tiramisu/blob/main/docs/installation.md#docker) · [Configuration](https://github.com/MrRobotoGit/tiramisu/blob/main/docs/configuration.md) · [Releases](https://github.com/MrRobotoGit/tiramisu/releases)

![Tiramisu live swarm: torrents, peers, caches and players in one graph](https://raw.githubusercontent.com/MrRobotoGit/tiramisu/main/docs/screenshots/ui-network-light-v5.gif)

## What it does

Tiramisu turns torrents into ordinary, seekable `.mkv` files on a FUSE virtual filesystem. Plex, Jellyfin, Infuse or any player reads them like files on a local disk, while every byte is fetched live from the BitTorrent swarm. Nothing is downloaded in advance, there are no temporary copies and no storage quota.

- **Streams, never downloads.** Each `.mkv` is a live torrent with the correct size, fully seekable.
- **A library that maintains itself.** The sync engine finds titles on TMDB, picks the best release from Prowlarr or Torrentio, upgrades to 4K, follows TV series and adds your Plex Watchlist.
- **Music and audiobooks**, read-only, ready for Plex and Plexamp.
- **Playback protection.** Adaptive Shield bans peers that send bad data; the read-ahead adapts to the bitrate.
- **Friends.** Nodes connected by invitation help each other's streams and can share a library.
- **Control Panel, Dashboard, Library API and MCP server**, all on `:9080`, with optional sign-in and HTTPS.

## Tags

| Tag | What it is |
|-----|------------|
| `latest` | The latest release |
| `X.Y.Z` (e.g. `1.14.3`) | A specific release |
| `nightly` | Built every night from the `dev` branch when it changed: fixes before they are released, less tested |
| `nightly-<sha>` | A specific nightly build |

Images are multi-arch: `linux/amd64` and `linux/arm64`. Each one passes a smoke test (start, health, sign-in, state database, clean shutdown) before it is published. The same images are on `ghcr.io/mrrobotogit/tiramisu`.

## Run

Tiramisu mounts a FUSE filesystem, which Docker blocks by default: the container needs `/dev/fuse` and `SYS_ADMIN`.

```bash
docker run -d \
  --name tiramisu \
  --restart unless-stopped \
  --device /dev/fuse \
  --cap-add SYS_ADMIN \
  --cap-add NET_ADMIN \
  -v /path/to/state:/state \
  -v /mnt/tiramisu-mkv-real:/mnt/tiramisu-mkv-real \
  -v /mnt/tiramisu-mkv-virtual:/mnt/tiramisu-mkv-virtual:rshared \
  -p 9080:9080 \
  mrrobotogit/tiramisu:latest
```

Then open `http://<host>:9080/control` to configure it. Keep `/state` on a volume: it holds the configuration and the state database, and anything written inside the container is lost on `docker rm`.

The full guide covers persistent state, updates, mount propagation, Plex/Jellyfin and Samba: [Installation → Docker](https://github.com/MrRobotoGit/tiramisu/blob/main/docs/installation.md#docker).

## Requirements

- `linux/amd64` or `linux/arm64`; a Raspberry Pi 4 (4 GB) is the minimum tested baseline. On amd64, AVX2 is strongly recommended.
- Plex or Jellyfin, a TMDB API key and a Plex token for the sync engine.

## Screenshots

![Dashboard in light mode](https://raw.githubusercontent.com/MrRobotoGit/tiramisu/main/docs/screenshots/ui-dashboard-light-v3.png)

![Library page in light mode](https://raw.githubusercontent.com/MrRobotoGit/tiramisu/main/docs/screenshots/ui-library-light-v3.png)

## License

GPLv3. Source, issues and documentation: [github.com/MrRobotoGit/tiramisu](https://github.com/MrRobotoGit/tiramisu).
