# Add local files to Ether

Ether can play videos from folders it can read, including a drive in your
server, a USB drive, or a NAS share. **Sonarr and Radarr are optional.** Ether
can match movies and episodes from their names and metadata, or show personal
recordings in a **Home videos** library. Your files stay where they are.

## Add a folder

1. In the Ether console, open **Libraries → New library → Folder on this
   server**. This is the option for local folders.
2. Browse to the folder or enter its full path and select **Go**. Select
   **Add folder**. You can add more folders before selecting **Continue**.
3. Choose **Everything from this source**, or choose **Add rules** to narrow
   what the library shows.
4. Choose **Movies**, **TV shows**, **Movies & TV shows**, or **Home videos**.
   Choose **Movies & TV shows** for a folder with both. Choose **Home videos**
   for things like family recordings. Give the library a name and select
   **Create library**.

Use the path **as Ether sees it**. That might differ from the path on your
laptop or the one another app uses.

- **Docker.** Add a read-only media mount under the Ether service's existing
  `volumes` in Compose. Apply the updated Compose file, then add
  `/media/movies` in Ether for this example. Keep your existing data mount.

  ```yaml
  services:
    ether:
      volumes:
        - /srv/media:/media:ro
  ```

- **Windows.** Try a full path such as `D:\Media\Movies`. For an SMB share,
  you can use a network path such as `\\nas\media\Movies` if the account
  running Ether can read it. Drive letters you map when you sign in may be
  unavailable to a Windows service.
- **NAS on Linux.** Mount the SMB or NFS share on the machine running Ether,
  then use its mounted path, such as `/mnt/nas/movies`. If Ether runs in
  Docker, also mount that directory into its container as shown above. Give
  Ether permission to list folders and read the files.

## If you use Sonarr or Radarr

Connect the app in **Integrations**. Ether asks it for its root folders and
automatically registers the ones it can map to readable folders. When Ether
can tie a file to a Sonarr or Radarr record, it uses the IDs from that record
for an exact match. For TV it also uses Sonarr's season and episode numbers
for that file.

If the apps see different paths, enter a path mapping on the connection. For
example, map Radarr's `/movies` to Ether's `/media/movies` when both point to
the same files. A mapping tells Ether where to look. The folder still needs
to be mounted and readable. If Ether cannot tie a file to an Arr record, it
can match the file using its own folder scanner.

## Name files so Ether can match them

Use the title and release year for movies. For TV, use a folder named for the
show and put the season and episode numbers in each filename. These are paths
inside the folders you add.

| What you have | Example |
| --- | --- |
| Movie | `Arrival (2016)/Arrival (2016).mkv` |
| TV episode | `Doctor Who (2005)/Season 01/Doctor Who (2005) - S01E01.mkv` |
| TV special | `Doctor Who (2005)/Specials/Doctor Who (2005) - S00E01.mkv` |
| One file with two episodes | `Season 01/Doctor Who (2005) - S01E01E02.mkv` |
| Movie split into parts | `Arrival (2016) CD1.mkv` and `Arrival (2016) CD2.mkv` in the same folder |
| Movie edition | `Blade Runner (1982) {edition-Final Cut}.mkv` |
| DVD or Blu-ray folder | `Arrival (2016)/VIDEO_TS/` or `Arrival (2016)/BDMV/`. Keep the disc structure together so Ether can find the main feature. |
| Disc image | `Arrival (2016).iso` |
| Stream link | `Arrival (2016).strm`, a text file containing a playable HTTP or HTTPS URL that Ether can reach |
| Movie metadata file | `Arrival (2016).nfo` beside the video, or `movie.nfo` in the movie's own folder |
| TV metadata files | `tvshow.nfo` in the show folder and an episode NFO with the same name as the episode video, ending in `.nfo` |
| Subtitle beside a video | `Arrival (2016).en.srt` or `Arrival (2016).en.forced.srt` beside `Arrival (2016).mkv` |

Use the special's episode number in your catalogue. An NFO from a media
manager can give Ether a title ID and episode numbers. You can also add an ID
tag to a name, for example `Arrival (2016) {tmdb-329865}.mkv`, when names
alone are ambiguous.

## When a file needs a look

When Ether needs a closer look, open the library's **Sources** tab and select
the **file not matched** count on the folder row to open **Unmatched files**.
Pick a suggested title or use **Search**. For a show, confirm the season and
episode numbers and select **Save match**. You can also choose **It's a home
video** or **Ignore**. If Ether reports an unreadable file, check that the
file and its location are readable from Ether, then rescan.

Ether watches local folders where the system supports it. For network shares
and when watching is unavailable, it checks the folder on a timer. On a folder that
Docker Desktop, WSL or a virtual machine shares from its host, it also checks
once an hour. To check
now, open the folder's **More actions** menu in **Sources** and choose
**Rescan**.

If a drive or share goes offline, Ether keeps the recorded files and their
matches. Playback from that folder is unavailable while it is offline.
Bring the same drive or share back at the same path and let Ether check it
again, or choose **Rescan**.

## Usenet and debrid mounts

You can add a folder served by altmount, rclone, or zurg if it is mounted where
Ether can read it. If the library folder contains links to a separate mount,
use **Sources → More actions → Link folder…** to allow that target folder.
For links using different paths in Sonarr or Radarr and Ether, configure the
mount paths on the Arr connection as well.

Ether adds ordinary video files on network and virtual mounts it recognizes from
the folder listing and file details, and looks inside a file when you first play
it. It can still read a small sample to check whether a file has moved, and read
small metadata files such as NFOs for matching. A mount can fetch data from its
provider to serve these reads.

On other folders, Ether opens a new or changed video, disc image, or `.strm`
file and reads a small sample to recognize it if it moves: up to 16 KiB each
from the start, middle, and end, or the whole file if it is 48 KiB or smaller.
A background pass with ffprobe also learns things like running time and
available tracks.

If an rclone, nzbdav or other network mount hangs, Ether waits about 15 seconds
for the file and then plays another copy, if your sources have one. Other films
and the rest of the server go on meanwhile. The wait is that long so that a
sleeping disk has time to wake up.

A container that is restarted while a mount hangs may stay off, because Docker
allows only 10 seconds for stopping. Allow more with `docker stop -t 60`, or
with `stop_grace_period: 60s` under the service in your compose file. If it
stayed off, start it again once the mount answers.

## Put folders and catalogue sources in one library

A movie or TV library can combine folders and catalogue sources. Open the library's **Sources** tab and select **Add
source**. Choose **Folder on this server** and **Add folder**, or choose a
compatible catalogue source and select **Save**. For example, you can add
your movie folder to a library that already uses a movie catalogue. Libraries
fed by Sonarr or Radarr keep their connected source.
