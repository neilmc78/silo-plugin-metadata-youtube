# Silo YouTube Metadata

A [Silo](https://github.com/Silo-Server/silo-server) metadata plugin for downloaded YouTube videos. Single videos show as films, whole channels as TV shows, and every title gets a content rating that works with Silo's profile age limits.

## Folder layout

One **Mixed** library holds both channels and single videos. Put **YouTube** first in every metadata list in its settings: Movie, Series, Season and Episode.

```
YouTube/
  @ChannelHandle/
    Season 1/
      2009-10-25 - Exact YouTube Title [videoID].mp4
  Single Video Title [videoID]/
    Single Video Title [videoID].mp4
```

- **Channels.** Each channel folder needs a `Season 1` folder, so Silo treats it as a show. The date is the YouTube upload date. The title must match YouTube's exactly when the channel uploaded several videos on the same day. Match each channel once by hand.
- **Single videos.** Give each one its own folder. A loose file at the top level is treated as a film too, but a library that was ever a TV Shows library can group loose files together as versions of one item. The ID must be in the file name; Silo strips tags from movie folder names.
- **yt-dlp** writes the channel layout for you:

  ```
  -o "%(uploader_id)s/Season 1/%(upload_date>%Y-%m-%d)s - %(title)s [%(id)s].%(ext)s"
  ```

Separate TV Shows and Movies libraries work too; in a TV Shows library the `Season 1` folder is optional. The sections below have the details.

## Single videos (movie library)

Silo hands a metadata source the title it parsed from the file name, never the path, and it strips tags from movie folder names first. So the video ID has to be in the **file name**:

| File name | Notes |
|---|---|
| `Never Gonna Give You Up [dQw4w9WgXcQ].mp4` | yt-dlp's default name (`%(title)s [%(id)s].%(ext)s`) |
| `Never Gonna Give You Up {yt-dQw4w9WgXcQ}.mp4` | Also `{youtube-…}`, `[yt-…]` or `(yt=…)` |

Open **Match** on the video and pick the YouTube result. Silo only matches automatically when the title closely resembles the file's, which a YouTube result rarely does. You can also search for a watch link or a bare 11-character ID.

## Channels (TV library)

Each channel is a show and each upload an episode, listed by its YouTube title and upload date, oldest first, with no season or episode numbers. Name each channel folder with its channel ID or handle, and start each file name with its upload date:

```
Rick Astley [UCuAXFkgsw1L7xaCfnd5JJOw]/2009-10-25 - Never Gonna Give You Up [dQw4w9WgXcQ].mp4
Rick Astley [@RickAstleyYT]/2009-10-25 - Never Gonna Give You Up [dQw4w9WgXcQ].mp4
```

yt-dlp writes this layout with:

```
-o "%(channel)s [%(channel_id)s]/%(upload_date>%Y-%m-%d)s - %(title)s [%(id)s].%(ext)s"
```

- **Channel ID.** yt-dlp fills it in. By hand: on the channel's page, **More about this channel → Share channel → Copy channel ID**, or use the `@handle` shown under the channel name.
- **Handle on its own.** A folder named just the handle, such as `@RickAstleyYT`, works too. Silo turns dots and underscores in folder names into spaces, so the plugin tries each space as `_` and `.`; a handle with more than three of them needs the channel ID instead.
- **Season folders** are optional in a TV Shows library. In a **Mixed** library each channel needs one, or Silo treats each video as a film: `@RickAstleyYT/Season 1/2009-10-25 - Title [ID].mp4`. The folder's name only tells Silo the channel is a show; `Season 2009` works too. yt-dlp writes that with `-o "%(uploader_id)s/Season 1/%(upload_date>%Y-%m-%d)s - %(title)s [%(id)s].%(ext)s"` (`uploader_id` is the channel's handle).
- **Two uploads on one day** are told apart by the title after the date, which yt-dlp writes exactly as YouTube shows it.
- **Matching.** Match each channel folder once, by hand, in the Match dialog. Its episodes then link by date on their own.
- **Seasons.** All of a channel's uploads sit in one season. Turn on **Seasons by year** to split big channels into one season per year instead, then refresh each channel's metadata. Episode numbers come from the upload date so they never shift; Silo shows the title and date, not the number.

Channels need an API key. Listing a channel costs about one request per 25 uploads (a 2,000-video channel costs about 80), and the list is kept for 24 hours.

## Age limits

Every video and channel gets a content rating that Silo's profile age limits read:

| Video or channel | Rating |
|---|---|
| Age-restricted on YouTube | `18` |
| Made for kids, or on your **Kids' channels** list | `TV-Y` (all ages) |
| Anything else | Your **Default rating** |

The default rating is unrated unless you choose one, and Silo hides unrated titles from age-limited profiles unless its unrated setting allows them. So out of the box, kids' profiles see only made-for-kids videos and your listed channels.

To use it, choose the default rating and list your kids' channels in the plugin settings, give each child's profile an age limit in Silo, then refresh metadata on the YouTube library. Ratings are set when metadata is fetched, so titles fetched before a settings change keep their old rating until refreshed.

A channel is rated as a whole, and its episodes take the channel's rating, as Silo rates episodes by their show. The made-for-kids flag is the uploader's own declaration.

The ratings, the kids' channel list and channels all need an API key. Without one, single videos get their title, channel and thumbnail and are unrated.

## API key

The free YouTube Data API key allows 10,000 requests a day. The plugin stops at its **Daily request limit** (9,000 by default) until midnight UTC, and a title with no video or channel ID never calls YouTube.

1. In [Google Cloud Console](https://console.cloud.google.com/apis/library/youtube.googleapis.com), create a project and enable the YouTube Data API v3.
2. Under **Credentials**, create an API key. Under **API restrictions**, choose **Restrict key** and tick only YouTube Data API v3. For **Application restrictions**, choose **IP addresses** with your server's public IP if it never changes, otherwise **None**. **Websites** does not work: the plugin calls YouTube from the server, not a web page.
3. Paste the key under **YouTube** in the plugin settings, save, and run **Check Connection**.

## Setup

1. Install the plugin in Silo (**Admin → Plugins → Upload**) with the `plugin-linux-amd64` binary from a release.
2. Add the API key as above.
3. Put single videos in a movie library and channels in a TV library, each with **YouTube** first in its metadata sources. Elsewhere the plugin sits below TMDB and costs nothing on titles without a YouTube ID.
4. Choose a **Default rating**, and list channels that are safe for kids under **Kids' channels**, one per line.

## Build

```sh
make build      # ./plugin for this machine
make build-all  # dist/plugin-linux-{amd64,arm64}
make test
```

Pushing a `v*` tag, or running the Release workflow by hand, builds the binaries and attaches them to a GitHub release. A hand-run release takes the version to release, or bumps the latest tag's patch when left empty.
