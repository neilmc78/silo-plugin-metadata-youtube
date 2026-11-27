# Silo YouTube Metadata

A [Silo](https://github.com/Silo-Server/silo-server) metadata plugin for downloaded YouTube videos. It matches each video by the YouTube video ID in its file name and supplies the title, channel, description, upload date, category, length and thumbnail.

## Naming your files

Silo hands a metadata source the title it parsed from the file name, never the path, and it strips tags from folder names first. So the video ID has to be in the **file name**. Any of these work:

| File name | Notes |
|---|---|
| `Never Gonna Give You Up [dQw4w9WgXcQ].mp4` | yt-dlp's default name (`%(title)s [%(id)s].%(ext)s`), so most downloads already match |
| `Never Gonna Give You Up {yt-dQw4w9WgXcQ}.mp4` | Also `{youtube-…}`, `[yt-…]` or `(yt=…)` |

A video in its own folder works too, as long as the file inside carries the ID. A `{yt-…}` tag on the folder alone is not enough.

For a video that did not match, open **Match** and search for its watch link (`https://www.youtube.com/watch?v=…` or `https://youtu.be/…`) or its bare 11-character ID.

## With or without an API key

| | No key | YouTube Data API key |
|---|---|---|
| Title, channel, thumbnail | Yes | Yes |
| Description, upload date and year, category, length | No | Yes |
| Cost | None | 1 unit of the free 10,000-a-day quota per video per day |

Without a key the plugin uses YouTube's oEmbed lookup, which needs no account. A title with no video ID never calls YouTube, in either mode. Answers are kept for 24 hours, and with a key the plugin stops at its **Daily request limit** (9,000 by default) until midnight UTC.

The thumbnail is used as both poster and backdrop. It is 16:9, so poster cards crop its sides.

## Setup

1. Install the plugin in Silo (**Admin → Plugins → Upload**) with the `plugin-linux-amd64` binary from a release.
2. Put the videos in their own movie library, and in that library's metadata settings put **YouTube** first. Elsewhere it sits below TMDB by default and costs nothing on titles without a video ID.
3. Optional: in [Google Cloud Console](https://console.cloud.google.com/apis/library/youtube.googleapis.com), enable the YouTube Data API v3, create an API key, paste it under **YouTube**, save, and run **Check Connection**.

## Build

```sh
make build      # ./plugin for this machine
make build-all  # dist/plugin-linux-{amd64,arm64}
make test
```

Pushing a `v*` tag, or running the Release workflow by hand, builds the binaries and attaches them to a GitHub release.
