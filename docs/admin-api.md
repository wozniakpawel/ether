# Ether owner API

## OpenAPI

`GET /ether/api/openapi.json` returns the OpenAPI 3.1 document for the owner
routes registered on the running server. In the Console, open **Plugins ›
Developer reference › Owner API docs** to search the operations and download
the same document from the more actions menu for tools that read OpenAPI.

Send the current owner credential in `X-Ether-Admin-Token`,
`Authorization: Bearer`, or `X-Plex-Token`. To change settings, also send
`X-Ether-Request: 1` and use `Content-Type: application/json` for JSON bodies.
The document records route identities and includes method-less mounts under
`x-ether-route-mounts` where operations cannot yet be enumerated. Both token scopes
can download the document, which lists only the operations and restricted path
parameter values available to the caller.

See [Settings API parity](settings-api-parity.md) for read/write paths,
environment precedence and settings that belong to the deployment.

## Owner API tokens

Sign in as the owner and open **Your account → Sign-in & devices → API tokens**.
Choose **Create token**, give it a name, select an access level, and pick an
expiry date. The console uses the end of that day in your local time zone.
Copy the token before closing the drawer. Ether stores a hash and displays the
secret only in the creation response. The list shows each active token's access level,
expiry, and last authenticated use. Open a token and choose **Revoke** in the
drawer footer to end its access immediately.

Send the token in `Authorization: Bearer <token>` or
`X-Ether-Admin-Token: <token>`. Keep it in your script's secret storage and
pass it in a header. Ether's console listener, remote access, and reverse
proxy settings also apply to these requests. For a write, send
`X-Ether-Request: 1` and use `Content-Type: application/json` for a JSON body.

```sh
curl --fail-with-body \
  -H "Authorization: Bearer $ETHER_OWNER_API_TOKEN" \
  "$ETHER_URL/ether/api/status/catalog"

curl --fail-with-body -X POST \
  -H "Authorization: Bearer $ETHER_OWNER_API_TOKEN" \
  -H 'X-Ether-Request: 1' \
  -H 'Content-Type: application/json' \
  -d '{}' "$ETHER_URL/ether/api/libraries/$LIBRARY_ID/sync"
```

`ETHER_URL`, `ETHER_OWNER_API_TOKEN`, and `LIBRARY_ID` are variables in the
calling shell. Create and revoke the token on Ether. Cluster servers must
support token records before the owner can create one. Restoring a backup
revokes existing tokens.

### Access levels

**Read only** (`read`) covers `GET /status`, `GET /status/{name}`,
`GET /llm/health`, and `GET /local-folders/health`, relative to
`/ether/api`. Named status reads include `artwork`, `cache`, `catalog`,
`catalog-jobs`, `clients`, `database`, `prefetch`, `providers`, `storage`,
`stream`, `updates`, `upload-budget`, and `widget`.

**Full access** (`full`) adds the operations in the
[full-scope allowlist](../internal/admin/owner_api_full_routes.txt) and the
`hwaccel`, `indexers`, `remote`, and `sessions` status providers. Supply the
`/ether` prefix ahead of the patterns in the allowlist. For example, use
`POST /ether/api/libraries/list` to find a library ID,
`POST /ether/api/libraries/{id}/sync` to refresh a library, and
`POST /ether/api/local-folders/roots/{id}/rescan` to scan a folder. Config
operations are available for `availability`, `downloads`, `extras`,
`personalize`, and `quality`, with read access to `transcode`.

Use an owner sign-in for console-only operations. These include token
management, changing an existing password, sending another invite, pairing, secret-bearing
configuration, backup export and restore, Live TV stream credentials, and
plugin installation and grants, including `ether plugin dev --server`.
MCP pairing continues to issue its own credentials for the MCP endpoint.

An expired, revoked, or invalid token receives HTTP 401. A valid token used
outside its scope receives HTTP 403. If failed token attempts hit the limit,
Ether responds with HTTP 429 and a `Retry-After` header.

### Manage tokens with an owner sign-in

| Request | Result |
| --- | --- |
| `GET /ether/api/owner-api-tokens` | Active token metadata in `tokens` |
| `POST /ether/api/owner-api-tokens` | HTTP 201 with the one-time `token` and its metadata in `record` |
| `DELETE /ether/api/owner-api-tokens/{id}` | HTTP 204 after revoking the token |

Creation takes JSON with a `name` of 1–64 characters, one `scope` of `read`
or `full`, and a future `expiresAt` in Unix milliseconds. Token metadata
includes `id`, `name`, `scope`, `createdAt`, `expiresAt`, and `lastUsed`.
Use the record ID for revocation. `lastUsed` is zero until the token first
authenticates.

## Kept titles

The owner and full-scope owner API tokens can use these routes. Console
administrators need `sources.view` for GET and HEAD and `sources.manage` for
the other methods. `{key}` is the catalogue rating key of a film, an
episode or a show ([Keep a show](#keep-a-show)). A season, or a show where a
single title is searched or picked for, gets HTTP 400 with code
`kind_not_supported`.
Send the write headers described above. The writes for a film or an episode take
no body and no
query parameters; either gets HTTP 400 with code `invalid_request`.

Keep is off until the owner switches it on: `PUT /ether/api/config/keep` with
`{"enabled":true}`, without a restart. While it is off every request here but
GET, HEAD and `DELETE /ether/api/kept/{key}` answers HTTP 409 with code
`keep_off`, nothing is searched, added or read for kept titles, and Play does
not use their copies. Adds and
removals that are already open are still settled, except that a download which
has reached an account waits for Keep to be switched on. What is kept stays
listed, and its
items stay protected from automatic removal. A list has `enabled`, true while
Keep is on. In the console the switch is under **Releases › Profiles**, for the
owner.

### Where releases may come from

A quality profile (`quality`) and the household's kept copies (`keep.versions`)
can each have `sources`:

| Field | Meaning |
| --- | --- |
| `from` | `debrid` or `usenet`; absent for both |
| `indexers` | the IDs of the indexers that may serve, a plugin source as `plugin:<id>`; absent or empty for all |

A profile's `sources` hold for everything that uses it, playing included. Those of
kept copies hold for Keep alone and only narrow what the profile allows:

```json
{ "versions": [{ "id": "household", "sources": { "from": "debrid", "indexers": ["my-indexer"] } }] }
```

`PUT /ether/api/config/keep` takes `versions` beside `enabled`, and a key that is not
sent stays as it is. Only the ID `household` is known. An indexer with
`onlyWhereChosen` (`indexers`) serves only where such a list names it.

Whoever may not serve is not asked: not searched, no feed read, nothing fetched, no
debrid account asked under `usenet`. An unconditional release rule that requires or
avoids a protocol or one indexer has the same effect. With `from` set to `usenet` an
add-on is asked only if it declares a Usenet source or `indexers` names it, and
torrents that it lists are dropped. The ID of an indexer that was deleted allows
nobody. Copies that are there already stay and play.

| Request | Result |
| --- | --- |
| `GET /ether/api/kept` | Lists kept titles, a page at a time, with search, filters and sorts |
| `GET /ether/api/kept/{key}` | Returns the keep of one film, episode or show |
| `PUT /ether/api/kept/{key}` | Adds the caller's reason; the first keep fixes the profile and queues the first job |
| `DELETE /ether/api/kept/{key}` | Removes the caller's own reason. With `?for=all`, also for a show, the reasons of lists and requests too, and no list brings the title back |
| `PUT /ether/api/kept/{key}/episodes/{episode}` | Switches one episode of a kept show on or off |
| `POST /ether/api/kept/{key}/retry` | Runs a timed wait again now |
| `POST /ether/api/kept/{key}/search` | Searches again |
| `GET /ether/api/kept/{key}/preview` | Tells what a policy would keep of a show |
| `GET /ether/api/kept/{key}/candidates` | Returns the title's last candidate review |
| `POST /ether/api/kept/{key}/candidates` | Runs a candidate review and returns it |
| `GET /ether/api/kept/{key}/season-candidates` | Returns an episode's list from its season's last search |
| `POST /ether/api/kept/{key}/season-candidates` | Searches the season of a kept episode and returns the episode's list |
| `POST /ether/api/kept/{key}/pick` | Picks a release from the title's candidate review |
| `DELETE /ether/api/kept/{key}/pick` | Drops the title's pick |
| `POST /ether/api/kept/confirm-loss` | The owner accepts what a frozen account has lost |
| `GET /ether/api/kept/profiles` | Counts what is kept with each quality profile |

A keep names its quality profile. `GET /ether/api/kept/profiles` returns `profiles`,
each with its `name`, how many `titles` (films and episodes) and `shows` are kept with
it, how many titles of an import from Sonarr or Radarr are still to be (`imports`), and
`gone`, true when there is no such profile and none has taken its place. Nothing is
searched for the titles of such a one, and they keep their copies; a Search answers
HTTP 409 with code `profile_gone`.

A save of the settings that renames or removes a profile says so in the `quality`
section, with `formerProfiles`: `[{"from":"HD","to":"Full HD"}]`. `from` is not a profile
after the save and `to` is one, or it is refused as invalid. Kept titles, shows and
imports, the rules and the defaults then have `to`, and a stored list of candidates goes
on counting after a rename. A rename starts no search. With another profile, none for
something better starts, but a title still without a copy may be searched for. The
server keeps the entries, says itself whether one is `renamed`, and does not need them to be sent again.
An entry can also name a profile that has been gone for long: that is how its titles
get another one. Without an entry a save that takes a name away with which something is
kept answers HTTP 409 with code `profile_in_use` and the numbers in `profiles`, and
saves nothing. HTTP 503 with code `profile_use_unknown` means that the numbers could not
be read. An answer with `profilesFollow` means that the save counts, and that the titles
get the new name a little later.

When too much of what is kept on an account is missing at once, or the
account lists nothing at all, the account is frozen: none of its copies is
marked gone until a later reading finds enough of them again or the owner
confirms the loss. `POST /ether/api/kept/confirm-loss` does that with
`{"account":"...","set":"..."}`: the configured provider ID, and the name of
the missing copies as they were shown. It returns `{"confirmed":true}`; those
copies are gone. When a copy came back, another is missing, the freeze is
over, or the provider was switched off or uses another key or account,
nothing is changed and the answer is HTTP 409 with code `changed`. Only the
owner can do this; anyone else gets HTTP 403.

The list takes these parameters, each at most once. An unknown or empty
value gets HTTP 400 with code `invalid_request`; only `q` may be empty.

| Parameter | Meaning |
| --- | --- |
| `page` | The page, from 1 (default) to 100000 |
| `limit` | Titles on a page, 1 to 100 (default 50) |
| `q` | Up to 100 characters. Every word must be part of the title's name, its show's name, its year or its shown release name; case, accents and punctuation do not matter, and an apostrophe is left out (`oceans` finds "Ocean's") |
| `status` | Only titles that are `ready`, `downloading`, `looking`, `waiting` or `problem` |
| `warning` | `1`: only titles with a `warning` |
| `sort` | `kept` (when it was kept, the default), `title`, `status`, `quality`, `size` or `account` |
| `dir` | `asc` (default) or `desc` |

With any of them except `limit` the response has `keeps`, `batches`, and:

- `page` and `limit`, as used.
- `total`: how many titles the search and the filters select.
- `counts`: how many titles the search alone selects, for each of the five
  statuses (0 included), and `warning`, how many of them have a warning.
- `frozen`: the accounts that reported so many copies missing or failed at
  once that nothing is done about them until enough copies are seen again or
  the owner confirms it. Each has `service`, `at` (since when), `missing` and
  `failed`; the owner and administrators with Sources manage also get
  `account` (the configured provider ID), `name`, when the owner named it, and
  `set`. `missing` and `failed` are how many torrents would be written as gone
  and as failed. One with a copy of each is in both numbers, and one that
  another copy on the account covers is in neither. Both can be 0: then copies
  that were lost in the day before the freeze still keep it. `set` names
  exactly these copies and changes when they do.

A page past the last one has no `keeps`. A title without the value sorted by
(no stored name, no release, no known size or copy) is last in both
directions, and equal titles stay in the order they were kept (`sort=kept`
with `dir=desc` is exactly the reverse of `asc`). Episodes sort
by title under their show, by season and number. `status` sorts problems
first, then downloading, looking, waiting and ready. `quality` goes by the
release name: height, then source, then HDR. `account` goes by the first
service, in the order Ether uses the accounts, that has a copy. A hidden
release name is not searched and has no quality to sort by, so it changes
neither the total, the counts nor the title's place.

The search, the filters, the sorts and the counts read an index that is
written with each change to a title, so a title whose pin, stored file or
account has just changed can be listed in its old place for a moment. What
is said of each title is always read from the sources. A name the catalogue
has changed is searched and sorted by at the latest an hour later. After an
upgrade or a restore the index is built in the background; until it is
built these requests answer HTTP 503 with code `keep_upgrading`.

`POST /ether/api/kept/confirm-loss` with `{"account":"...","set":"..."}`, both
from an entry of `frozen`, ends that freeze: what was missing is gone, what
had failed is failed, and neither counts towards another freeze. Only the
owner can do this. It returns `{"confirmed":true}`. When a copy came back,
another joined, the freeze is over, or the account was switched off or got
another key, nothing is changed and the answer is HTTP 409 with code
`changed`: load the list again and show the new numbers. A
confirmed copy that the account lists as finished later counts as there again.

The console stream sends `kept.changed`, without data, when a title was
kept or unkept, by a second person too, when its state, warning, name, place
in a sort or search text changed, and when an account was frozen or freed. All
changes within a second are one event; fetch the page again. What moves no
title sends none: a further copy on another account, the progress of a batch,
the time of a next try, a probe that measures a file. So the page also needs a
slow poll. The stream is for the owner only: other administrators poll.

Without `page`, `q`, `status`, `warning`, `sort` and `dir` the list is the
older one, oldest keep first. It returns `next` when another page may follow;
pass it back as `after`. `after` and `attention` cannot be used together with
the parameters above. With `attention=1` the
list holds only the kept films and episodes that need the owner: their job
does (nothing could be added, a wait outlasted its bound, or the provider
wants a file selection), a release picked by hand did not open when it
was last played (`openFailed`), its copy was gone three times in 30 days or cannot be put back, or its episode was renumbered; `after` must be the whole `next` it
returned. The episodes that only a kept show keeps are one entry there, the
show's: its `kind` is `show`, `warnings` says how many of them need the owner,
and `titles` has one of them with its `title`, `season` and `episode`. This
older list has no other shows. The list also has `attention`, true when such a title needs the
owner, an account is frozen, a kept list asks or a profile is gone, `attentionLists`, how
many lists ask, and `attentionProfiles`, how many names of profiles are gone that
something is kept with. The paged list has the last two too. While an upgrade is
still building that view, `attention` is left out and `attentionPending` is
true; the rest of the list is unchanged and `attention=1` answers HTTP 503
with code `keep_upgrading`. Until the upgrade has built the index the list
reads, both GET forms answer that 503.

Both GET forms return `keeps` and `batches`. A keep has `keepId`, `key`,
`kind` (`movie`, `episode` or `show`), `createdAt`,
`profile`, `mine` (the caller keeps it),
`keptByOthers` (someone else keeps it too, or a list, also one that it has left),
`keptByShow` (the show it belongs to keeps it, which counts as no person), `left`, true
when only lists kept it, or its show, and want it no more (the copy it has stays, and
nothing is done for it), and its `titles`. An episode that
only its show keeps is on no list; its own GET answers it. When the
catalogue knows the title it has `title` and `year`, and an episode
`showTitle`, `season` and `episode`. A title can be kept in several versions, each with
a quality profile and a copy of its own; no route makes further ones yet. `titles` then
has one for each version with the same `key`, the first version first. A further one has
`version`, the household's name for it, and its own `profile`; the first one has neither.
The keep then has `versions`: how many are `ready`, `of` how many, and `status`, that of
the version that is the furthest from ready, by which the lists count, filter and sort
the title, once. A further version there never was a copy of has the status `waiting`
where another title would be a `problem`, and no `warning`. The attention list
has a title once, with the first of its versions that warns. Each title has `key`, `kind` and
`state`: `ready`, `not-held/<detail>` or `needs-you/<need>`.
`needs-you/failed-on-account` means the provider lists the title's release
as failed or expired in two account reads at least six hours apart, no
other item of the release is known to have the title's file, and nothing is
replacing it. While reads leave open whether another item has it, the title
stays `ready`, until one a day after the first such read leaves it open too. It ends when a read shows the copy finished again
or finds another copy with the title's file. `not-held/unconfirmed` is a
copy from Usenet that is not known to be whole on the present providers: they
are others than before and have not been asked yet, an article was missing and
is asked for once more after an hour, or the stored NZB describes the file
otherwise now. The stored NZB can still play. It has `check` with `reason`
(`providers-changed`, `articles-missing`, `file-changed`, or why the last
look came to nothing: `provider-trouble`, `unproven`, `unreadable`, `no-answer`) and `at`, when it was last
asked for, and `nextAt`, when it is asked for again (not known after a change of the
providers: all copies are asked for one after another). It has no `places`. `status` is the
state in one word: `ready`; `problem` for every `needs-you` state, and for
`not-held/looking` when no job is working on it; `downloading`; `looking` for
`not-held/looking` and `not-held/looking-another`; and `waiting` for the
other `not-held` states. `warning` is there when the title gives the owner
something to see to, whatever its state, with `code` (`nothing-added`,
`account-full-or-paused` (it has waited for long for an account, with a job of its
own or as a lost copy), `select-files`, `open-failed`, `removed-repeatedly` (its
copy was gone three times in 30 days; it is still put back, once a day at
most), `gone-from-account` (its copy cannot be put back, see `loss`) or `renumbered`: its
number is another episode's now, or no episode's, so nothing is searched for it
by itself, and a copy it has is not the right one there; the copy stays, and Play
does not take it. The warning ends when the title is right again, when `search`
binds another copy, or at once with `search` when the title has none) and `at`, since when. A
`renumbered` one has `blockedBy` when the title has a place to go to and
another kept title has it: `key` of the first one in the way, and `season` and
`episode` when the key says them. `media` says what the file is, as far as it is known: `height`,
`source` (`cam`, `screener`, `dvd`, `hdtv`, `webrip`, `webdl`, `bluray` or
`remux`), `hdr10` and `dolbyVision`. It comes from the release name until a probe has measured the
kept file; then `measured` is true, though `source` is still the name's. The
read of one title also has `videoCodec`, `audioCodec`, `channels` (such as
`5.1`), `atmos` (the name's word), `bitrate` in bits a second,
`audioLanguages` and `subtitleLanguages` as codes (`en`, `pt-br`), where
known. A hidden release name says nothing here. The read of one title also has
`upgrade` for a title with a copy: `state` says where the copy is with what the
title's quality profile upgrades to, judged by the release name that the copy was
chosen by. `reached`: nothing better is wanted, except a repair of the same
release by its own group; with `why` `unlisted` the copy is of a quality that the
profile does not list, in at least the resolution of the one to stop at, and nothing
replaces it. `below`: something better is, with `why` `quality` or
`score`; a copy of a quality that is not listed gives way only to a listed one of a
higher resolution, and a recording from a cinema to any listed one. `none`: the profile has neither a quality order nor a maximum height,
so a higher resolution is always better. `off`: the profile upgrades nothing.
`unknown`: it cannot be said, with `why` `unknown-copy` (the name does not say
the quality, or is hidden), `unknown-target` (the profile names a quality to
stop at that is none of its own, or none its maximum height lets in) or
`unknown-profile` (the profile is gone). Show `below` as "better wanted", and
`unknown-target` as something to correct in the profile. A pin or a
hand pick does not change it. `searching` is true
while a better copy is looked for: after a Search until that is over, also while it
waits, or while an add that the feeds led to is open. While Keep is off it is not there. It is left out when the title is not stored. The lists do not have
it. `pinned` is
true when the title has a strict pin; a fallback pin does not count.
`working` is true while its job is queued or running. `found` is true while
the job waits after its add of a found release did not reach an account,
for example because the account was full or adds were paced; that is not
the same as `not-held/no-release` (a search found nothing). `noSources` is true
beside that state when the [settings](#where-releases-may-come-from) leave nobody to
ask for the title's profile, or for that of the version it stands for.
`not-held/adds-off` means this server does not add for the title.
`not-held/left` means that a title that has `left` has no copy that plays, because it went
or is not the right one: nothing comes in its place, and it is no problem.
`not-held/not-released` means the title is not out yet, or, with
`homeRelease`, that it is a film in cinemas: Keep does not search for it
before it is out at home, unless films are available at once (the mode
`immediate`). It looks at the dates again once a week, and daily in the last
week. A source that has listed a home release of it starts the search sooner,
but not while such a release is refused as a likely fake: until shortly before a
known digital or disc date, or, when none is known, in the film's first weeks in
cinemas. `homeRelease` has `date`, the known home release
date (the digital or disc one, or the one on television where no such date is
known), left out while none is known, and `searchFrom`, when Keep searches for
it at the latest. `search` looks for it at once.
`loss` is there while the title's copy is gone or failed and nothing has
replaced it: `cause` (`gone`, `failed` or, of a copy from Usenet, `articles`: articles of
its file were missing at every provider twice, an hour or more apart, while other posts were there), `at` (left out for a loss from before
the server wrote it down), `times` (which loss of the title it was in 30 days),
and, unless the title's own repair is under way, `waits` with `nextAt`, when it
goes on. A copy that is gone is put back by itself: the same torrent on the account
that lost it, without a search. The title is `not-held/waiting` while that is still
to come. A copy that failed, or that cannot be put back, is replaced: the title gets
another release by the same search, ranking and accounts as any kept title, except
one whose copy a person picked or that has a strict pin. A pin that chooses another
release than the lost one brings that, unless a person picked the lost one. So is a copy
from Usenet whose articles are gone; it is asked for again once a week until then, and
stays if it is there. It is then
`not-held/looking-another`, or says what its own job waits for, and `waits` is
`another`, with `nextAt` when that job goes on or the loss is looked at again. A job
that made its ten adds in vain is followed by the next a week later; until then the
title warns `nothing-added`. For the episodes of a show the season gets the release. Where
there are Usenet providers too, an episode that the season's search did not bring has a
job of its own then, and at once where no account takes adds. `waits` says why nothing begins now. It has its time: `its-turn` (ten
releases in six hours for one account, or for all Usenet providers together), `once-a-day` (it had its try for the day)
or `account-wait` (the account has no room, cannot be read or named a time). `frozen`
(the account, see `frozen` above) and `adds-off` (it takes no adds) have the time of
the next look. For these three the title waits for its own account for a day after the
loss. Then it gets another release if another account can take one, except a picked or
pinned one. Whatever still waits with `account-wait` after that day warns
`account-full-or-paused`. Another job goes on, `nextAt` being
the time that job waits for, if it does: `with-pack` (another title of the same
torrent leads its repair) or `search` (the title's own search or pick, which a
repair does not take the place of). A picked or pinned release cannot be had, and the
title warns `gone-from-account`: `given-up` (refused, dead or not to be had; tried
again each day, or after a week where the account did not get it done), `unfit` (the torrent has nothing for the title), `sent-twice` (it was sent
twice to an account that does not prove that it did not arrive) or `no-account`
(the account it was lost on is not in use any more). Something else has to end
first: `older-server` (a live server does not know this yet), `blocked` (a block, or
a strict pin of another release, is against the copy that a person picked, or a
block against the pinned one), `auto-off` (only its show keeps it, and
the show is set to begin nothing by itself), `not-wanted`, `renumbered`, `pick` (a
release was picked and could not be had), `add-open` (an earlier add is not settled)
`failed` (the copy that a person picked, or that is pinned, has failed) or
`articles-missing` (so are articles of one from Usenet). With
`blocked`, `failed` and `articles-missing` the title warns `gone-from-account` too.
`unverified` is true for a bound copy that is not proven yet; nothing is
searching for it. A title with a bound release has `release` (`name`,
`size`), `places` and `confirmedAt`. A release name that could carry a
link, a credential, a hash or control characters reads `Release name
hidden`, and then `release` also has `nameHidden: true` (so a client need
not match the text). `places` is a list of objects such as `{"service":"Real-Debrid"}`,
one for each service with a present copy covering the file, and
`confirmedAt` is the latest time an account read saw such a copy. The place
of a Usenet copy is `Usenet`: nothing is on an account, the server has the
NZB, and `confirmedAt` is when articles of the file were last asked for and
found: all of them when it was chosen, later a sample as Play takes, and all
again when one was missing. It is asked for again after as long as its post is
old, a day at least and 30 days at most. It
counts for the Usenet providers it was checked on: when they change, the
title is `not-held/unconfirmed` until the new ones were asked. A title
whose job is active has `batch`; `batches` gives the `total`, `finished`
and `adds` of each batch on the page, on both lists. `nextAt` is when a
timed wait runs again; a wait that only new evidence or a Search ends has
none, and neither has "no release found" or "adds off". A title whose
latest job for its current release is a pick (see Picking a release) has
`pick` with `status` (`queued`, `waiting`, `pending` or `failed`), `protocol`
(`usenet` for an NZB, absent for a torrent), `name`
(passed through the same rule as `release`, with `nameHidden: true` when
it is hidden), `size` when known, and
`outcome`: for a failed pick why it failed (`refused`, `failed`,
`not-arrived`, `no-account`, `gone`, `stalled`, `sends-spent`, `no-nzb`,
`articles-missing`, `wrong-file` (the release has the file the title was marked
`renumbered` with, or a Usenet release does not have the title's file),
`not-media` or `unclear`), otherwise
the job's outcome, for example `adds-off`. A title can be `ready` and have
a `pick` while a replacement is being added. A title whose kept copy did
not open at Play has
`openFailed` with `reason` (why the open failed: `gone`, `file-missing`,
`other-item`, `not-ready`, `not-selected`, `ambiguous`, `not-chosen`,
`wrong-file`, `refused`, `link` or `identity`), `at` (when that reason was first
seen for the title's current release), and `picked: true`
when the release was picked by hand; such a title is also on the attention
list. It goes when a kept play of the same release opens, or when the
title's release changes. The title's state does not change.

With `details=1` (given once, only as `1`) the owner and administrators with
Sources manage also get on a bound title `boundAt`, `boundBy`, `releaseId`, `matchesPin` (a strict pin names that
release), `infoHash` for a torrent, and `copies`: each account whose copy
covers the file, once, never a copy marked gone: one that is there before one
that is `pending`, and that before a failed one, with `account` (the
configured provider ID), `name` when the owner named the account, `service`,
`origin` (`matched`, `added` or `served`), `status` (`present`, `cached`,
`pending` or `failed`) and `seenAt`. A Usenet copy is on no account and has no `account`. A title
whose job is active also gets `job` with `status`, `outcome`, `reason`,
`tried`, `adds`, `coverage`, `selectionStop`, `waitingSince` and
`updatedAt`, where known, and `sourceMissing: true` while it waits to look once
more, at `nextAt`, for a source that its last search went without, or because the
catalogue could not say which film the releases are of. A job whose title's number is another episode's now,
or in the catalogue no more, has the outcome `waiting` and no reason; it looks
again some hours later, and at once when the title has moved to its episode.
A title that has had a candidate review gets
`interactiveSearchAt`, the time of its last one. Anyone else asking gets the plain response. These
come from what Keep stored; a read asks no provider and writes nothing. A
time that is not known is left out.

For one title (`GET /api/kept/{key}?details=1`) the same people also get its
history, on two lists beside `keeps`, both newest first and empty when there
is nothing to tell:

- `attempts`: each add, once, with the title's `key`, `attempt` (its ID, for a
  release ruled out without an add none), `at` (when it started, or when it
  ended if the start was not recorded), `endAt` once it ended, `name`
  (`nameHidden: true` when it is hidden), `size`, `account`, `accountName`
  when the owner named the account, `service` and `result` (below). A release
  that was ruled out without an add is listed with no account. An add that
  never left the server is not listed.
  One that is about a further version has `version`.
- `history`: every event, with the same fields but `endAt`, and `event`:
  `kept` (`reason` says why, `owner` for a person), `stopped`
  (`result: "still-kept"` while something else keeps the title),
  `searched`, `add-started`, `add-ended`, `tied` (bound to a copy that was
  already there, or to an NZB; `reason` says by what, `match` or
  `pick`; `result: "unproven"` when a Usenet provider denies articles of it that it
  may well have, so that not all of them could be proven), `replaced` (a better release
  took the place of the title's copy, here `name` and `size`; `result` says why:
  `quality`, `score` or `revision`, a repair by its own group), `picked`, `pick-cleared`, `switched-on` and `switched-off` (the
  episode by itself, in a kept show), `show-changed` (of a show: what of it is
  kept, or how; `result: "narrowed"` when a part was taken away),
  `season-searched` (of a show: Ether searched the `season` by itself; `result`
  is `answered`, `unanswered` when no source answered, or `unasked` when none
  could be asked), `season-add` (of a show: Ether began to add the release
  `name` for the `season`), `lost` (no usable copy on an
  account in use has the title's file any more; `result: "failed"` when the
  provider still lists one and marks it failed), `found-again` (a lost or
  failed copy is there again, or another one is found), `repair-started` (its
torrent is put back), `repair-ended` (that cannot be had for now; `result` says
why, as for an add, or `unfit`: the title's profile, pins or blocks do not take it
any more, or `no-file`), `repair-another` (another release is looked for in place
of the lost one `name`; `result` says why: `failed`, `given-up`, `unfit`,
`sent-twice`, `no-account`, `blocked`, `adds-off`, `frozen`, `account-wait` or `articles-missing`, as `waits`
above; the events after it say which release the title gets), `list-left` (its list does
not have it any more; what it has stays), `list-back` (the list has it again), `version-on` and `version-off` (a person has the title kept in a
version, or not any more; what is held of it stays) or `renumbered` (the
  show's episodes got other numbers; `result` below). A search gives `found`
  (the number of releases), the release it chose with `why` (`best`, `next`,
  `picked` or `held`), `coverage`, and `sourceMissing: true` when a source did
  not answer or was not asked, or when the catalogue could not say which film the
  releases are of. Repeated searches with the same end
  and the same choice are one event with `times` and `firstAt`; `at` is the
  latest. `listId` is the list that keeps the title or did, for whoever may see that
  list. The owner alone gets `userId`, who acted, `askedBy`, whose request it was, and
  `approvedBy`, who approved that or switched the list on.

The `result` of `renumbered`:

| `result` | The kept title |
|---|---|
| `followed` | is at its episode, with its copy or still looked for |
| `needs-you` | is kept for an episode that is no longer at its number and cannot be followed; it waits for the owner, with its copy if it has one |
| `searched-anew` | was kept for an episode that is no longer at this number; from here on another one is looked for, because the owner searched or picked. `was` and `now` are the two episodes' ids at the provider that numbers the show, such as `tvdb:4211` |

A kept episode follows when the show's provider gives it another number: its
copy, its work and the events above go with it. What belongs to the number
stays there and does not follow: the watch state, pins and blocked releases.
Events from a title that was at the number before can be among those of the one
that is there now. Fix match does not move what is kept.

The `result` of an add, in both lists:

| `result` | The add |
|---|---|
| `pending` | is open: sent, or about to be (`attempts` only) |
| `unknown` | ended, and its end was not recorded (`attempts` only) |
| `arrived` | is on the account and the title has it |
| `refused` | was refused by the provider, now or earlier |
| `account-full` | was refused because the account has no room |
| `failed` | was accepted, and the provider then failed to get it |
| `unfit` | is on the account, and the title does not take it: it is no better than the copy that the title has, its file is not the one that its name says, or the title's profile, pins or blocks are against it now |
| `stalled` | was accepted, and its download did not move for a day (two, where it waits for its metadata or the provider does not say that it transfers and how far it is). One that waits for its turn, or is paused, is waited for as long as it takes; the item stays on the account |
| `not-arrived` | was sent and is not on the account |
| `no-account` | cannot be looked up: its account is no longer configured |
| `left-on-account` | was still open, or arrived, when nothing waited for it any more: what came of it stays on the account |
| `gone` | was not made: the picked release is no longer found |
| `no-nzb` | of a Usenet release: the indexer would not hand over the NZB |
| `articles-missing` | of a Usenet release: articles of the title's file are gone |
| `wrong-file` | was not made: the title is marked `renumbered`, and the picked release has the file it was marked with, or is on no account with another one. Of a Usenet release: the NZB does not have the title's file |
| `not-media` | of a Usenet release: it is encrypted, a disc, or has no video |
| `unclear` | of a Usenet release: its download was cut short. The indexer may have counted it, so it is not made again |

A Usenet release is added to no account, so it has no `add-started`: one that
could be used is `tied`, one that could not ends with one of the last five
results, `service` `Usenet` and no `account`.

The `result` of a search:

| `result` | The search |
|---|---|
| `matched` | found a copy that is on an account |
| `adding` | chose a release, and its add was started |
| `not-sent` | chose a release, and its add never left the server |
| `no-release` | found nothing that fits |
| `none-better` | found nothing better than the title's copy |
| `exhausted` | found releases, and none could be added |
| `adds-off`, `awaiting-add`, `downloading`, `waiting`, `waited-too-long`, `account-unreadable`, `selection-stopped` | left the title's job waiting: this is its `reason`, or else its `outcome` |

A search that found something better than the title's copy and could not add it
does not wait: its job is over, and `adds-off`, `awaiting-add`, `account-unreadable`,
`selection-stopped` or `exhausted` says why.

`search` is there once a search was recorded: the last one's `at`, `found`
and `result`, and its `version` when it was for a further version of the title. A turn
in which the settings leave nobody to ask is none.

Later versions add kinds and results: show one you do not know as it is. The
lists show a title's newest 100 events. They stay while the title is kept;
once nobody keeps it they are not shown, and they go when its newest event is
180 days old. A title kept again before that has them back. What is not on the lists can still
have happened: they start empty for titles kept before this version, a server
of an older version records nothing, and a restored backup brings the history
up to that backup. No event has a link, a hash or a
provider's message, and nothing Keep or Play decides comes from the history.

`PUT` returns `keepId`, `key` and `profile`. Keeping a title that is
already kept adds the caller's reason and keeps the first keeper's profile.
When a provider gives a show's episodes other numbers, a kept title is at its
former number for a short while. Until it has moved, `PUT` for the episode that
is at that number now, or for the kept one at its new number, answers HTTP 409
with code `changed` and keeps nothing, rather than reporting one episode as
kept for the other. A title that is `needs-you/renumbered` answers the same
until Search has bound another copy, or has begun when the title has none.
A title the catalogue does not know gets HTTP 404. `DELETE` returns
`removed` and `stillKept`, true when another person, or its show, still keeps
the title. It deletes nothing on any account; the keep goes when its last
reason goes.
A caller with no reason on the title gets HTTP 404.

Retry and Search each replace the title's current job with a new job in a
batch of their own and return `batch`. They answer HTTP 409 with code `busy`
while the title's job is queued or running, or an add for the title is
still being confirmed. Retry needs a timed wait, which includes "no release
found" and "adds off", and otherwise answers 409 with code `not_eligible`.
Retry, Search and `pick` answer that too for an episode that only its show
keeps and the show does not want: keep the episode first.
Search also replaces a wait that only new evidence ends and starts again
after a job has finished. Each new job has its own limit on adds. Retry of
a waiting pick keeps the picked release. Search answers 409 with code
`picked` while the title's latest job is a pick, waiting or failed; drop the
pick first. It answers 409 with code `changed` while the title is kept for
another episode than its number has now. If the kept one still has no place in
its show an hour after Keep first noticed (it is nowhere, it is there twice, or
another kept title is in its place), Search, a candidate review and a pick are
for the episode that is there now. While such a job goes on, the title stays at
its number. The file that the title was marked with is not taken again, and
its release is not added again: Search goes on to the next one, and a pick of it
fails.

Search for a title that is `ready` looks for a better copy, by the title's quality
profile: one search, then at most three adds or checks of Usenet releases, best first.
A better release takes the place of the copy once it is on an account, or proven whole
on Usenet; until then, and if there is none, the title stays as it is. A release of
another cut is never better: an Extended copy gives way to a better Extended one alone,
and a copy without such a word to one without. Theatrical, Remastered, Restored,
Criterion, Anniversary Edition, IMAX and Open Matte are no other cut; any other word
before "Cut" is one ("US Cut"). A workprint is an early copy, as a cinema recording
is, and gives way to any real release. It never goes back to a release it let go that
way. Of the search the title shows only `searching` in its `upgrade`: it stays
`ready`, without a `job`, a warning or an alert, whatever comes of it, the `batch` that
Search returned is not among the `batches`, and Retry answers `not_eligible`. Its `history`
says how it went. It waits for no account to have room, and ends after a day at the
latest. If the copy is lost meanwhile, that comes first. The copy that was replaced stays
on its account. Search answers HTTP 409 and changes nothing with these codes:

| Code | The title |
|---|---|
| `upgrades_off` | has a profile that upgrades nothing |
| `unknown_target` | has a profile that names no quality it could stop at, or that is gone (`upgrade` above) |
| `unknown_copy` | has a copy whose name does not say its quality |
| `picked` | has a copy that a person picked, or a strict pin |
| `account_frozen` | has its copy on an account that is frozen |
| `older_server` | cannot be upgraded while a server of the cluster runs an older version |

What the feeds bring does the same without anybody's Search, and without a search of the
indexers: of the rows of a feed those are taken that are better than the copy by their
name, best first. That is for a title that somebody keeps by itself, and for an episode of
a show whose policy has `auto` and `feeds`. One such upgrade is at work at a time and at
most 20 begin in 24 hours. These are upgrades, not adds: each makes at most three adds or
checks. They come after everything else that Keep has to do, and none begins while a title
waits for an account to have room. A release that such an upgrade tried in vain is not
tried again by itself for that title; Search is not bound by that. While an add of one is
open, Search and a pick for the title answer HTTP 409 with code `busy`, and no other such
upgrade begins. A row whose name has no season, and any row of an anime, is tried for the
newest 50 episodes alone.

When an episode gets a season pack, the other episodes of the show that have a copy get
their own files of it where these are better, if the policy has `auto`. Nothing is added
for that, and it is not one of the 20.

### Keep a show

A show is kept by the household, with what any of its people wants of it. Each of
them has a wish of their own; the show's `policy` is all of them together, and what
nobody wants any more goes. An approved request counts as the wish of whoever asked.
What [lists](#kept-lists) want of a show counts only while no person keeps it, also
again when the last one stops. Its profile, and what is said of a single episode, are
for everybody. A wish and a policy have the same form:

| Part | Meaning | Left out |
| --- | --- | --- |
| `seasons` | `"all"`, new ones too, a list as `[1,2]`, or `"none"`; at most 200, each 1 to 9999 | `"all"` |
| `future` | `true`: also whatever comes out from the day of `since` on, in any season | `true` |
| `since` | RFC 3339 time that `future` counts from | As in the caller's last wish, or now |
| `specials` | `true`: season 0 | `false` |

The whole show is `{"seasons":"all"}`; some seasons and whatever is still to come,
`{"seasons":[1,2]}`; only what is new, `{"seasons":"none"}`.

`PUT /ether/api/kept/{key}` for a show without a body adds the whole show to what
the caller wants. It takes nothing away, neither from them nor from anybody else: who
is the first to keep a show that lists keep wants also what those do.
With a body it says all that the caller wants from then on. Besides a wish the body
can have:

- `profile`: the library profile, for everybody. Without it the first one to keep
  the show settles it. Beside `keepId` and `revision` the body can have it alone:
  then nobody's wish changes, and a caller who does not keep the show does not
  keep it by that.
- `keepId` and `revision`, as the show was read. They are needed when somebody
  keeps it already. When it was changed since, or nobody or somebody else keeps
  it by now, the answer is HTTP 409 with code `changed`: read it again.
- `set`: see below.

It returns `keepId`, `key`, `profile`, `revision`, `wish` and `policy`. The
episodes follow in the background. A season that the catalogue never loaded is
loaded first, and a kept show has its newest season refreshed about once a day.

A body that would let go of episodes that have a copy changes nothing at first. The
answer is HTTP 409 with code `lets_go`; its `error` has `letsGo`, how many they are,
and `set`, a name for exactly these. The same request with that `set` does it. If
others would go by then the answer is `lets_go` again, with their name. An episode
counts also while its lost copy is being replaced, and when an earlier change is
still to let go of it. One that somebody keeps by itself, or that another person's
wish has, does not. Nothing is deleted on any account. While the catalogue does not
have the show's episodes, a change that takes something away is refused with HTTP
409 and code `not_loaded`. Any other is done, also while an earlier change is still
to let go of episodes.

`DELETE /ether/api/kept/{key}` for a show ends the caller's part in it, without
asking, and returns `removed` and `stillKept`, which is true also when only a list
keeps it from then on. A preview with `without=me` says before what goes. With
`?for=all` it ends what lists and requests want of it too. A show that is stopped
while Keep is off keeps its episodes until Keep is on again.

`PUT /ether/api/kept/{key}/episodes/{episode}` with `{"kept":false}` switches one
episode off, or on with `true`, whatever the policy says, for everybody. Off lets go
of its copy at once. `id`, from the preview, says which episode is meant if its
number changes meanwhile. It returns `kept` and `stillKept`, which stays true when
somebody keeps the episode by itself. Every episode that the preview lists can be
switched, also right after the show was kept. One that the show does not have gets
HTTP 404.

`GET /ether/api/kept/{key}` for a show returns it as the one entry of `keeps`, with
`kind` `show`, no `titles`, its `revision`, `warnings` when some of its episodes
need the owner, and `show`:

- `status`, `held` and `wanted`: as on the list.
- `policy`, and `wish` when the caller has one.
- `complete`, `counts` and `seasons`, as a preview of the policy gives them; each
  season has its `progress`.
- With `details=1`, for the owner and Sources managers, `by`: each person's
  `userId` and `wish`. `history` and `attempts` are the show's own.

On the list a show is one title with `show`: `held` of its `wanted` episodes, those
that are out, have a copy, and `status` is `problem` when an episode needs the owner
or its copy is gone, `downloading` or `looking` while something is at work or has
its turn, `waiting` while an episode is missing or none is wanted yet, and `ready`
otherwise. It has no quality, size or account to sort by. An episode that only the
show keeps is not on the list by itself.

### Preview of a show

`GET /ether/api/kept/{key}/preview` tells which episodes of a show a policy
would keep. `{key}` is the show's; for one season, name it in `seasons`. The
route changes nothing. It reads the episodes the
catalogue has stored and what is kept already, and asks no metadata provider,
no indexer and no account. Only the owner and administrators with Sources
manage can use it; a Sources viewer gets HTTP 403 with code `forbidden`.

These parameters are the policy, each at most once and never empty:

| Parameter | Keeps | Without it |
| --- | --- | --- |
| `seasons` | `all`, seasons as `1,2,5`, or `none`; at most 200, each 1 to 9999. A chosen season is kept as a whole, with the episodes it is still to get; `all` includes new seasons | `all` |
| `future` | `1`: also every episode of any other season that is out on the UTC day of `since` or later, or whose time is not known | `1` |
| `since` | The moment `future` counts from, as RFC 3339 time | As in the caller's wish, or now |
| `specials` | `1`: season 0. Nothing else brings in specials | `0` |

`without=me` stands in place of these: the policy is then what everybody else
wants of the show, so the answer is that of the caller's `DELETE`.

`season` lists the episodes of one season only (0 to 9999, 0 the specials); `page` (from 1)
and `limit` (1 to 100, 50 without it) page through the episodes. None of the
three changes the counts.

An episode has the date the title page shows. If the owner locked the date, it is
the locked one, even where a recorded release has changed what the title page
shows. The episode is out on that date, or when a playable release of it was recorded, if that was
earlier. One without a date is out at the latest when a playable release of it
is recorded or when a later episode of its season or of a later season is out,
whichever was first, and in any case once the show has ended or if it was
entered by hand. Other episodes tell nothing about a special. An episode
whose stored date cannot be read is dated by its release and by later episodes in the
same way, but the end of the show or an entry by hand does not make it out.

`future` compares `since` with the latest time an episode can have come out. A
release that is found later therefore never brings an old episode back. A date
that is filled in or corrected later can change the answer, and so can a wrong
one, also for the undated episodes before it.

A response has `key`, `title`, `year`, `at` (the time it holds for), `policy`
as it was understood, `ended`, `order` (the `source` and `kind` of the episode
order the household sees the show in; a person's own choice of order does not
count) and:

- `counts`: `included` (kept, and out), `upcoming` (kept once out), `leftOut`,
  `unknown` and `kept` (kept now by themselves, whatever the policy says).
  Episodes that the show's provider counts and the catalogue has not stored are
  `unknown` if the policy would or could keep them, and `leftOut` if not.
- `complete`: whether it is certain that every episode the policy would keep
  is stored. It is false when a season the policy would keep was not loaded to
  the end or is short, also when nobody knows how many episodes are missing and
  `unknown` is 0. With `future` alone, what is missing from a season does not
  count if a later season shows that it is older than `since`. A season that is missing altogether, or a list of seasons that
  was not loaded, counts only if the policy would keep episodes of it: with
  `seasons=all`, with `future`, or if the policy names that season. For
  `specials` it counts while the list was not loaded and has no season 0.
- `letsGo`, for a show that is kept: how many episodes with a copy go if the
  caller wants this of it, and `set`, their name for `PUT`, unless it is 0. They
  are missing when the show's episodes are not known now. `keepId` and `revision`
  are the show's as this was worked out.
- `next`: the next episode to come that would be kept and has a date.
- `seasons`: each known or chosen season with `season`, `chosen`, `complete`,
  `episodes` (how many it has as far as is known) and the same counts. A season
  that was only announced, without a count, is not `complete`. When a show that
  TMDB has is seen in a TVDB order, TMDB's specials are added to that order's
  and nobody counts them all: season 0 is listed and never `complete`, so with
  `specials` the whole answer never is. An order that was never loaded lists no
  season at all, season 0 neither. A season of a show that is kept as a whole
  has `progress`, whatever the policy asked about: `held` of the `wanted`
  episodes that are out have a copy, and while some do not, `state` says why and
  `until` when Ether looks again, if that is known.
- `page`, `limit`, `total` and `episodes`: each stored episode with `key`,
  `season`, `episode`, `absolute` when the order has it, `title`, `airsAt`
  when it has a time of its own, `aired`, `state` (`included`, `upcoming` or
  `left-out`) and `why`, what decided: `season`, `specials` or `future` of the
  policy, or `choice` when it was switched on or off by itself. `id` is who it is
  at the provider that numbers the show, and `goes` is true when `letsGo` counts
  it. An episode that has a copy and that the catalogue does not list any more is
  at the end of its season, `left-out` with `why` `not-listed`; it stays until it
  is switched off or nobody keeps the show. An episode kept already has `kept` with `keepId`,
  `profile`, `mine`, `keptByOthers`, `keptByShow`, `left`, and `state` and `status` as
  in the list.

| `state` of a season | Meaning |
| --- | --- |
| `adding` | A release is being added |
| `queued` | It is its turn soon |
| `due` | It is searched again at `until` |
| `person` | Somebody searched the season just now and may pick a release first |
| `held` | A torrent that is held may have the episodes and could not be read |
| `account` | No account takes what was found |
| `source` | No source can be asked. Without `until` its quality profile has none that can have torrents, or none knows the show. One that is added, or that the profile may use from then on, starts it again |
| `release` | It was searched often enough and nothing was found. A search that went without a source and found nothing is repeated once. A new episode or an edit of the show starts it again, and a release that the feeds bring is taken; a source that is added does not |
| `sends` | Ten jobs in a row ended without a copy, also those that added nothing. It goes on at `until`, or once there is a new episode, a copy or an edit of the show |
| `pin` | Pins choose the releases of the episodes that are missing |
| `no-search` | It cannot be searched as a season: specials, or a show that goes by date |
| `retry` | It could not be read just now |
| `elsewhere` | The episodes without a copy are not looked for as a season: somebody searches or picked for them, their copy was lost, or they got another number |
| `adds-off` | Nothing may be added to an account |
| `off` | The show adds nothing by itself, or it is on none of its lists any more and only what it holds stays |

A copy on an account that belongs to no kept title is not told: only reading
the accounts would show it. Neither is an episode in a pack that is held for
another kept episode.

| Status | Code | When |
| --- | --- | --- |
| 400 | `invalid_request` | A body, an unknown, repeated or wrong parameter, or a key that is not a rating key |
| 400 | `kind_not_supported` | The key is not a show's |
| 403 | `forbidden` | An administrator without Sources manage |
| 404 | `not_found` | The show is not in the catalogue, or is an adult title |
| 503 | `keep_unavailable` | Keep is not available on this server |
| 503 | `keep_upgrading` | An upgrade of Keep has not finished, and an episode on the page is kept |
| 500 | `keep_failed` | Any other failure |

### Candidate reviews

A candidate review shows the releases Keep's own search finds for a kept
film or episode and why each one it would not take was ruled out. Only the
owner and administrators with Sources manage can use the two routes. A
Sources viewer is refused with HTTP 403 on both: `admins_forbidden` on
`POST`, as on every Kept change, and `forbidden` on `GET`. Both take no body
and no query.

`POST` runs one review: one Keep torrent search for the title under its
stored profile, using the same sources, share, pacing and rules as Keep's
automatic search, and at the same time one listing read of each debrid
account that has a library listing (at most 16). It reads no file details,
checks no cache, adds nothing and changes no job. The search keeps its own
30-second limit, and one 45-second limit covers the whole review: search,
account reading and saving. A press can therefore take longer than other
Kept requests. The stored list is a snapshot of what Keep currently
considers available: the review trusts the search's own completeness, as
Keep's automatic search does. A complete search replaces the list, even
with an empty one; an incomplete search that found torrents from indexer
sources is stored with `partial` true. An incomplete search that found no
torrent from an indexer source (library rows do not count), including one
withheld for missing title evidence, stores nothing: the earlier snapshot
and its tokens stay, and the press answers 503 `search_failed`. A known
limit: a source that returns nothing without searching (an anime-only
indexer asked for a film, a source plugin the tunnel rule refuses, a
Stremio source with no usable lookup id) counts as a complete answer,
for the automatic search too, so a review whose only sources are such
saves an empty list; so does a review with every torrent source disabled.
Presses for the same title on the
same server while a review runs share that review; presses on different
servers of a cluster each run their own. Shutting the server down cancels
a running review and starts no new one. `GET` returns the
stored review and asks no indexer or account. Neither the list nor any
read of keeps loads a stored review, apart from `GET` on this route.

Each review replaces the last, including with an empty list, and is
removed with the keep, or by a daily clean-up once it is 14 days old: the
title then has none, as if never reviewed. A response has `state`: `none`
(never reviewed), `ready`, `expired` (six hours after `searchedAt`, by the
database clock) or `stale` (the keep's profile or settings, or the bound
release, changed since). An expired or stale list is still returned, without tokens.
`searchedAt`, `pickableUntil` and `profile` describe it. `pinned` is true
while a strict pin chooses the release. `coverage` lists the kinds of
Keep's own source refusals the search met, as on a job. `heldIncomplete`
is true unless every active debrid account was read completely by a
listing that can prove a release is not there; accounts without a listing
(Premiumize, Debridge) and presence-only or rolling listings (TorBox,
Torrin, Debrid-Link, Offcloud) leave it true. `nonTorrents` counts the releases of other protocols left out while the
server has no Usenet providers, and is 0 once it has: Usenet releases are listed then. `omitted` counts releases left off the list: at most 128
eligible and 64 ruled-out releases are kept, within a size limit.

`eligible` lists the releases Keep would take, best first, and `ruledOut`
the rest, in the order the release console uses. Each has `rank`, `protocol`
(`usenet` for an NZB, absent for a torrent), `name`, `source`, `origin` when known, `size`, `publishedAt` when known,
`quality` (`height`, `source`, `videoCodec`, `hdr10`, `dolbyVision`,
`audioCodec`, `atmos`, `channels`, `edition`, `group`, `languages`) and
`held`: `held` (finished on an account), `pending` (on an account, not
finished, including waiting for a file selection), `none` (`heldIncomplete`
is false and no account has it) or `unknown` (`heldIncomplete` is true
and no account shows it, or the release has no info hash). A Usenet release
is `held` when the server has its NZB and `none` when it has not.
`current` is true for the release the title is bound to. Names, sources
and origins that could carry a link, a credential, a hash or control
characters read `Release name hidden`; a row whose `name` is hidden has
`nameHidden: true`, and a hidden name also hides the `edition` and `group`
read from it. On a `ready` list an eligible
release with a known source has an opaque `token`. A ruled-out release has
`reason`, one of `resolution_below`, `resolution_above`,
`quality_excluded`, `source_not_allowed`, `size`, `cam_screener`, `hardcoded_subs`,
`blocked_format`, `release_preference`, `blocked_term_group`,
`audio_language`, `audio_unverified`, `language`, `fallback_only`,
`below_minimum_score`, `title_mismatch`, `episode_mismatch`,
`year_mismatch`, `air_date`, `runtime`, `posted_early`,
`identity_uncertain`, `not_media`, `passworded`, `sample`, `marked_bad`,
`title_blocked`, `no_info_hash` or `not_eligible` (any other reason). No
response carries links, magnets, info hashes, release or item IDs,
credentials or cache claims.

| Status | Code | When |
| --- | --- | --- |
| 400 | `invalid_request` | A body, a query or a key that is not a rating key |
| 400 | `kind_not_supported` | A show or season key |
| 403 | `admins_forbidden` | `POST` by an administrator without Sources manage |
| 403 | `forbidden` | `GET` by an administrator without Sources manage |
| 404 | `not_found` | The title is not kept as a film or episode |
| 409 | `pinned` | `POST` while a strict pin chooses the release |
| 409 | `not_released` | `POST` for a title that is not out yet |
| 409 | `changed` | The keep, its profile or the bound release changed during the review; or another episode is still kept under this number, because the show's numbers changed. Nothing was stored |
| 503 | `search_failed` | The search failed, or was incomplete and found no torrent from an indexer source, or the title could not be read from the catalogue; nothing was stored and the earlier list stays |
| 503 | `keep_unavailable` | Keep is not available on this server, or the server is shutting down |
| 503 | `keep_upgrading` | The upgrade that adds candidate reviews has not finished |
| 500 | `keep_failed` | Any other failure |

### Season searches

A season search asks the sources once for the whole season of a kept
episode and makes a list like a candidate review's, packs and single
episodes, for every kept episode of that season, each by its own keep's
profile. These routes search only when someone asks for it. The season of a
kept show Ether also searches by itself; its lists replace the earlier ones,
and are for each kept episode of the season that has no copy and no strict pin,
100 at most. The two routes take the key
of a kept episode, have the same access and the same rules for body and query
as a candidate review, and leave the title's own review as it is.

`POST` returns the pressed episode's list. The other kept episodes of the
season have theirs from the same search under `GET`. It looks at the 100
nearest to the pressed one and ranks those that are out; any other kept episode
answers with `unranked`. A season is searched at most once in ten minutes, from
whichever of its episodes, on every server of a cluster, and whatever came of
the search: a `POST` within that time asks nobody and returns what is stored.
Only an episode that was kept or got another number, or whose profile or bound
release changed, since that search began can start another, one press more also when that happened
while it ran. An indexer is first asked one query by ID. If that finds nothing,
the other queries follow in groups of up to four, or one by one when the
indexer has a daily limit or is behind Prowlarr, and the first group that finds
something ends the search. One that has nothing for the season is asked every
query it supports: up to three by ID, four for each title the show is searched
by, and up to four more to find out which of its categories to use. Answers are
kept like those of Keep's other searches, up to six hours, so a later search
can bring the same list without a request. The whole press takes at most 55
seconds. A complete search that finds nothing is a result too: its empty lists
replace the earlier ones. A search that fails, or that is incomplete and has a
result for no episode, stores nothing: the earlier lists and their tokens stay,
and the press answers 503 `search_failed`.

The response is a candidate review's, with these fields besides:

- `season`: the season that was searched, once there was a search.
- `search`: how the season's last search stands: `searching`, `done` or
  `failed`. The list can be of the one before it.
- `nextSearchAt`: when the season can be searched again. It is missing for an
  episode that changed since the last search began, and after a search that Keep
  made by itself: it can be at once. A press while such a search runs takes its
  place.
- `withheld`: true when the search answered but too little is known of this
  episode to rank what it found.
- `unranked`: true when the search answered but made no list for this episode:
  it was beyond the 100 ranked, not out, not readable in the catalogue in
  time, still kept for another episode than its number has now, or it changed
  while the search ran.
- `pack`, on a row that can hold several episodes: `seasons`, the seasons its
  name gives; `contents`; `keptEpisodes`, the numbers of the kept episodes of
  this season it has; and `accounts`, each configured account that has the
  torrent, with `account` (its ID), `name`, `service` and `finished`. The
  row's `size` is 0 when the source gave only that of one file.
  A Usenet row has an empty `accounts`: its `held` says whether the server has the NZB.
  `contents` is `named` when the release name lists the episodes, `known` when
  a file list Ether already stored has been read for them, and `unknown` in
  every other case: when the name says only the season, when releases may
  number an episode in more than one way, and for a pack that no episode may
  have. `keptEpisodes` is then empty, because nobody knows yet what the pack
  has.

A row of another single episode is left out. Everything else a rule refused is
under `ruledOut` with its reason, a pack of the wrong season included.
A token is used with `POST /ether/api/kept/{key}/pick` like any other, and a
pick ends the tokens of both lists of its title. It takes the release for
this one episode. The others do not take a pack from the pick alone: they use
it only once one of them is bound to it by an ordinary match. The job of such a pick looks for its release by a season
search at the source it came from, and asks no other. The pick ends as no
longer listed when that source answers without the release, or is removed or
switched off. While the source cannot be reached or refuses Keep, as a site
that is signed out does, the pick waits. In a cluster where one
server still runs an older version, that server searches for the episode
alone, and can end the pick as no longer listed; it adds nothing else in its
place. A pick made on that server does not end the tokens of the season's
list.

There is no season search for a film, a special, a show whose releases go
by date, or an episode whose type the owner set by hand or that has an attached
source. An anime is searched by its season in the catalogue, not by
absolute numbers.

| Status | Code | When |
| --- | --- | --- |
| 409 | `season_not_supported` | `POST` for a title that has no season to search |

The other answers are those of a candidate review. `changed` says that another
episode is still kept under the pressed number, because the show's numbers
changed. When an episode changes during the search, only its own list is left
out. A list goes when its episode gets another number.

### Picking a release

`POST /ether/api/kept/{key}/pick` takes exactly `{"token": "..."}`, a token
of an eligible release on the title's `ready` candidate list or its list from a
season search, and returns
`batch`. Only the owner and administrators with Sources manage can pick or
drop a pick. The server takes the exact release (its source, release, info
hash and file) from what the review stored; the request names nothing else.
A pick replaces a waiting job or follows a finished one, in a batch of its
own, and revokes every token of both lists: another manager's older list can
no longer pick. The rows stay readable. The job then looks only for that
release. If the release is already on an account it is bound without an
add. Otherwise it is added (one job, at most ten sends) where adds are on;
where they are off the pick waits, kept, with outcome `adds-off`. Temporary
errors wait on the same release. The pick fails, and never moves to another
release, when the provider refuses the release, the add fails or does not
arrive, the job's sends run out, or a complete search no longer lists the
release. On a title marked `renumbered` it also fails, with `wrong-file`, when
the release is the torrent the title was marked with, unless an account has that
with another file for the title. A search that misses some sources keeps
waiting. On a title that is already `ready` the bound release stays bound until the picked one
is verified and bound in its place; nothing is deleted from any account.

`DELETE /ether/api/kept/{key}/pick` takes no body and returns `cleared`. It
drops the title's pick, waiting or failed, and revokes the list's tokens. A
title with nothing bound goes back to automatic matching with a new job; a
bound title keeps its release and gets no job.

| Status | Code | When |
| --- | --- | --- |
| 400 | `invalid_request` | A query, a key that is not a rating key, a `POST` body other than one non-empty `token`, or a `DELETE` body |
| 400 | `kind_not_supported` | A show or season key |
| 403 | `admins_forbidden` | An administrator without Sources manage |
| 404 | `not_found` | The title is not kept as a film or episode |
| 409 | `busy` | The title's job is queued or running, or an add of the title is still being confirmed |
| 409 | `pinned` | A strict pin chooses the release |
| 409 | `choice_stale` | The token is unknown or revoked, or the list is older than six hours or no longer matches the keep, its profile, its episode or the bound release |
| 409 | `older_server` | The release is on Usenet, and one server of the cluster runs a version that does not know such copies |
| 409 | `changed` | Another episode is still kept under this number, because the show's numbers changed |
| 409 | `no_pick` | `DELETE` when the title has no pick |
| 503 | `keep_unavailable` | Keep is not available on this server, or the server is shutting down |
| 503 | `keep_upgrading` | The upgrade that adds candidate reviews has not finished |
| 500 | `keep_failed` | Any other failure |

## Kept lists

A viewer's watchlist or a collection can keep what is on it. Its `source` is
`watchlist:` with the viewer's ID or `collection:` with the collection's. A
collection has to be made of lists (Trakt, MDBList, Letterboxd, AniList, StevenLu,
TMDB lists) or of titles picked by hand, and show everybody the same titles. Of a
watchlist, titles that are known only from an RSS feed are not kept.
Reading needs Sources view, everything else Sources manage; the errors have the
form of those above. While Keep is off a list can be read, previewed, switched off
and have its titles let go; the rest answers HTTP 409 with code `keep_off`.

| Request | Result |
| --- | --- |
| `GET /ether/api/kept-lists` | The lists that are or were switched on, and what is missing before one can be |
| `POST /ether/api/kept-lists/preview` | Tells what a choice would begin; changes nothing |
| `GET /ether/api/kept-lists?source=collection:42` | The same for one source, and whether it can be kept |
| `GET /ether/api/kept-lists/{id}/titles?state=asking` | The titles of a list in one state |
| `DELETE /ether/api/kept-lists/{id}/stopped/{key}` | Takes back that a title was stopped, for this list |
| `PUT /ether/api/kept-lists` | Switches a list on, or changes what was chosen for it |
| `PUT /ether/api/kept-lists/asks` | Has a watchlist ask for what is added to it, or ends that |
| `DELETE /ether/api/kept-lists/{id}` | Switches it off. What has a copy stays |
| `POST /ether/api/kept-lists/{id}/answer` | Answers for the titles of a list that grew suddenly |
| `POST /ether/api/kept-lists/{id}/let-go` | Ends the list's part in the titles that it wants no more and that stayed (`left`) |

A choice is `{"source":"collection:42"}` with, optionally, one of `"first":25`
(only its first titles, 1 to 5000) and `"now":true` (only what is added from now
on), and `"shows":{"seasons":"all","future":true,"specials":false}`, how much is
kept of a show that nobody keeps yet; `seasons` is `all` or `none`. Without
`shows` it is the whole show. `PUT` also takes `seen`, the `titles` of the preview
that was shown, and `revision`, that of the list if it is there already. It confirms
what is on the list then: whatever comes later was added later. The answer has the list
with what became of its titles.

A viewer's watchlist is `watchlist:7`. Another viewer's also requires what it takes to see
it in the console, Viewers view and Library view, and to preview or change it Viewers
manage. Without that the answers leave it out and do not count it, and by its `id` there
is no such list. As on the viewer pages an administrator who is not the owner never sees the
owner's, and does not change that of another administrator. A list whose collection or viewer is gone is switched off.

Instead of being kept a watchlist can ask: what is added to it becomes a
[request](#requests) of that viewer, which waits for a yes. A watchlist does one of the two:
`{"source":"watchlist:7","asks":true}` switches a kept one off, and keeping it ends the
asking. What was on the watchlist when that began is not asked for, nor is a title that is
kept already or that the viewer may not see. At most ten of a viewer's requests are open; the
rest waits, the oldest first. A title that is taken off the watchlist before its answer is
asked for no more once it was missing from three new readings of the watchlist over 72 hours;
until then its request stays. While a viewer is switched off, their watchlist is not read and
asks for nothing; it goes on where it was once they are back. `"asks":false` ends the asking,
also while Keep is off. What was asked by then stays to be answered, however the asking ends.
When the watchlist keeps instead, a title that it begins to keep is approved for that viewer,
by whoever switched the list on.

A preview has `titles` (on the list), `counts` (of them that the choice counts),
`stopped` (of those, by hand; they stay so and are not in what follows),
`films` with `counts`, `kept`, `held` (kept, with a copy now or before) and
`waiting` (not out yet, without a date or only in cinemas), and `shows` with `counts` and `kept`. For the shows that
are not kept yet it adds up `seasons` and `episodes` to search for, `upcoming` and
`episodesUnknown`; `unknown` shows have nothing stored, and `uncounted` are beyond the
first 300. `days` is how long the searches for the seasons take at the least; what the feeds
bring of one is taken without waiting for its search. Nothing is searched for here,
so nothing tells what will be found.

`GET /ether/api/kept-lists` answers

```json
{
  "ready": false,
  "missing": ["feed"],
  "lists": [{
    "id": 4, "source": "collection:42", "name": "Westerns", "on": true,
    "first": 0, "now": true, "shows": {"seasons": "all", "future": true, "specials": false},
    "revision": 7, "has": 350,
    "titles": {"kept": 214, "waiting": 36, "asking": 30},
    "readAt": "2026-12-23T10:00:00Z", "newAt": "2026-12-23T06:00:00Z",
    "by": {"id": 1, "name": "Alex"},
    "gathering": true, "trouble": "old"
  }],
  "asking": [{"source": "watchlist:7", "viewer": 7, "name": "Alex", "waiting": 3, "readAt": "2026-12-23T10:00:00Z"}]
}
```

`missing` has `keep` (Keep is off: a list that is on keeps nothing more either), `servers`,
`monitor` (feeds are not watched), `feed` (no source gives one) and `accounts` (none takes
an add); `ready` is true without any. Of a list:

- `name` is that of the collection or the viewer when the list was last read, also once
  that is gone. It is left out if it is not known.
- `has` is how many titles the list had when it was last read anew, and `titles` how
  many are in which state, without those of none: `waiting`, `kept`, `asking` (for an
  answer), `beyond` (not among the first ones, or missing just now), `before` (there
  before "from now on"), `leaving`, `left` (wanted no more, but stayed: with a copy now or before, or a show of
  which an episode was switched off) and `stopped`.
- `readAt` is when it was last read, and `newAt` when all its accounts and lists had
  last been read anew by then. Each is left out if that never was.
- `by` is who switched it on; `name` is left out for one who is gone.
- `gathering` is there, and true, until all of the list was read once: a collection whose
  titles are still being matched, or an account that was never read. With `now`, what comes
  until then was there before.
- `trouble` is there only with one: `unread` (it could not be read), `old` (one of its
  accounts or lists was not read anew for 14 days, see `newAt`), `never-read` (one of
  them was never read, or not to its end; `now` and `first` cannot be chosen meanwhile) or
  `no-profile` (there is no profile to keep its titles with). For `unread`, `readAt` is
  when it could be read last, and for `old`, `newAt` is since when nothing new came.

`asking` has the watchlists that ask, for whoever may see that viewer's; `waiting` is how many
of its titles wait only because ten of the viewer's requests are open, 0 while fewer are.
`readAt`, `gathering` and `trouble` are as for a list, and `trouble` can be `rests`: the viewer
is switched off.

With `source` the same answer has only that list, or none if it was never switched on,
and says what the source is now:

```json
{
  "ready": true, "missing": [], "lists": [],
  "source": {"source": "collection:42", "name": "Westerns", "titles": 350, "keepable": true}
}
```

`neverRead` is there, and true, while some of the list was never read, as after the first build
of a collection whose titles are still being matched. `titles` is what is known by then, the
rest is kept too once it is read, and `now` and `first` cannot be chosen. With `"keepable":false`
there is `why` and no `titles`. A list that is on stays on meanwhile, except when its
source is `gone`:

| `why` | Meaning |
| --- | --- |
| `not-built` | The collection has to be built first, also after an edit |
| `private` | It is a viewer's own collection |
| `other-sources` | It has a chart, the catalogue or an add-on among its sources, or none |
| `per-viewer` | It is not the same for each viewer: by taste, or by what they watched |
| `changing` | It changes by itself: rotating, random or titles that are not out yet |
| `watchlists-off` | Watchlists are switched off |
| `gone` | There is no such collection or viewer |
| `unread` | It could not be read now, for another reason |

The answer is HTTP 200 for each of these. A `source` that is written in another way is
400, and another viewer's watchlist without the permission to see it 403.

`GET /ether/api/kept-lists/{id}/titles` takes `state` (`kept`, `asking`, `waiting`, `left`,
`before` or `stopped`), `limit` (1 to 100, 50 without) and `after`, and answers

```json
{
  "titles": [{"key": "1000000000000603", "kind": "movie", "title": "The Signal", "year": 1999}],
  "next": "1000000000000603"
}
```

in the order of the keys, so that what stays in the state is not skipped while the list
changes; what comes into it before the cursor meanwhile is there the next time the
titles are read from the start. `kind` is
`movie` or `show`; `title` and `year` are left out for one the catalogue does not know.
`next` is there when another page may follow; pass it back as `after`.

`DELETE /ether/api/kept-lists/{id}/stopped/{key}` has no body and answers
`{"allowed":true}`. Other lists that the title was stopped for are not changed. The list
then takes the title as one that was added to it; a list that is off begins nothing.

An answer is `{"revision":7,"yes":true}` with the `revision` that was shown.

`let-go` takes `{"seen":3}`, how many titles in `left` were shown, and answers
`{"letGo":3}`. With more of them now it lets go of none (`list_changed`); as many but
other ones it cannot tell. Titles that leave the list meanwhile stay, and called again
after a failure it goes on with the rest. The list keeps those titles no longer; nothing
is deleted from an account.

| Status | Code | When |
| --- | --- | --- |
| 409 | `lists_not_ready` | Something is `missing` |
| 409 | `list_not_built` | The collection has to be built first, also after an edit |
| 409 | `list_unread` | The source is no such list, or cannot be read now (`why`, with `?source=`) |
| 409 | `list_changed` | The list grew suddenly since the preview, or more titles are `left` than were `seen` |
| 409 | `never_read` | `now` or `first` while some of the list was never read |
| 404 | `not_found` | There is no such list, or the title is not stopped for it |
| 409 | `changed` | The list is another since `revision`, or there is one and none was sent |

## Requests

People of the household can ask for a film or a show. That is a question and nothing
else: nothing is searched for or kept until somebody says yes. A title is one request,
however many ask for it, and one person has at most ten open ones. It takes Sources view
to see them and Sources manage to answer. They come from [watchlists that ask](#kept-lists).

| Request | Result |
| --- | --- |
| `GET /ether/api/kept-requests?state=open` | The requests that wait for an answer, the oldest first |
| `GET /ether/api/kept-requests?state=answered` | Those that have one, the latest first |
| `POST /ether/api/kept-requests/{id}/answer` | Says yes or no to all who wait for the title |
| `POST /ether/api/kept-requests/{id}/allow` | Takes back a no, so that the title can be asked for again |
| `POST /ether/api/kept-requests/seen` | Notes that these requests were seen |

The lists take `limit` (1 to 100, 50 without) and `after`, the `next` of the page before,
and answer

```json
{
  "open": 1,
  "requests": [{
    "id": 12, "key": "2000000000000095", "kind": "show", "title": "The Signal", "year": 2024,
    "revision": 3, "openedAt": "2026-12-24T10:00:00Z", "new": true, "profile": "HD",
    "people": [{
      "id": 7, "name": "Alex", "via": "watchlist", "state": "open", "askedAt": "2026-12-24T10:00:00Z",
      "shows": {"seasons": "all", "future": true, "since": "2026-12-24T10:00:00Z", "specials": false}
    }]
  }],
  "profiles": ["HD", "4K"],
  "next": "1798106400000.12"
}
```

- `open`: how many requests wait, on whatever page.
- `off`: there, and true, while Keep is off.
- `new`: nobody who can answer has seen it. Each request is told of once, and not if it was
  seen before; what is new at a time is one notification.
- `profile`: the library profile a yes takes, that of the first who waits. For a title that
  is kept already it is the one it has, and a yes does not change it. Left out if there is
  none.
- `kept`: where a kept title stands now, as on the kept list: `ready`, `looking`,
  `downloading`, `waiting` or `problem`. Left out for one that is not kept.
- `profiles`: the library profiles that a yes can choose from, for whoever may answer.
- `people`: everybody who asked, the first one first. `state` is `open`, `approved` or
  `declined`; `via` is how they asked, and there may be new words for it. `shows` is how much
  of a show they ask for, in the form of a [wish](#kept-titles). `id` and `name` are there for
  whoever may see that viewer's watchlist, `answeredBy` for the owner. `cannotSee` is there,
  and true, for one who waits while that viewer is switched off, or while their
  libraries or restrictions leave the title out. A yes is possible all the same, but they are
  not told of it as long as that is so. An answer also has
  `answeredAt`, and a no its `word`.

An answer is `{"revision":3,"yes":true}` with the `revision` that was shown. A yes keeps the
title for each of those who wait, as if they had kept it themselves, and the answer closes
the request: either all of that happens or nothing. It can have a `profile`, and `shows`, how
much is kept of a show instead of what each asked for: `seasons`, `future` and `specials`.
What is new counts from when it was asked for. Whoever says yes does not keep the title. A no
can have a `word` for the people who asked, up to 280 characters. It stands until it is taken
back with `allow`: until then the same person cannot ask for the title again. Others can.

`seen` takes `{"ids":[12,13]}`, up to 100. While Keep is off there is a no and no yes.
Approvals are forgotten after 180 days, but not while the title is kept and whoever asked was
not told that it is there. What they kept stays kept.

A viewer reads their own with `GET /ether/api/me/requests` and the token of the viewer
portal, the latest first:

```json
{"requests": [{
  "key": "1000000000000603", "kind": "movie", "title": "The Signal", "year": 2014,
  "state": "here", "askedAt": "2026-12-24T10:00:00Z"
}]}
```

`state` is `open`, `approved`, `here` (approved, and there is something to play) or
`declined`, which can have the `word`. A viewer whose alerts are switched on also gets one
message for each title, when it is there or was refused.

| Status | Code | When |
| --- | --- | --- |
| 404 | `not_found` | There is no such request, or for `allow` no no |
| 409 | `changed` | The request is another since `revision`, or was answered |
| 409 | `unknown_title` | The catalogue does not have the title now |
| 409 | `older_server` | Another server of the household is too old for a yes |
| 409 | `keep_off` | A yes while Keep is off |

## Libraries of kept titles

A library can have kept titles as a source, like any other in the `sources` of
`POST /ether/api/libraries` and `PATCH /ether/api/libraries/{id}`:

- `kept-here:movie` and `kept-here:show`: what is here. That is each movie with a copy in
  any of its versions, and each show with such an episode, also one that is kept only for
  single episodes. A Usenet copy that new providers have not confirmed yet counts, though the
  `status` is not `ready` then.
- `kept:movie` and `kept:show`: all that is kept, with a copy or without. What only a list
  that let it go had kept is not in it, but is in what is here while its copy is.

A title is in it once, in however many versions it is kept. The library follows the release
mode and the viewers' rules like every other.

`GET /ether/api/libraries/catalogue-sources` names them, with the `group` `kept`, while Keep
is on, and otherwise only those a library has already. `itemCount` is how many titles one has.

The titles of such a library are a copy of what Keep says, made again soon after a change
of the kept list or of the library, and once an hour.
`POST /ether/api/libraries/catalogue-sources/{source}/sync` compares them now. While Keep's
own list is being built, for example after an update, a library stays as it is, and this
answers 503.

## Import from Sonarr or Radarr

Keep can take over what a connected Sonarr or Radarr has: its titles with their
monitoring, and the copies behind its files that are on the debrid accounts. Only the
server owner can do this. It changes nothing in Sonarr or Radarr.

| Request | Result |
| --- | --- |
| `GET /ether/api/arr-integrations/{connection}/keep` | How far it is, and once all is read what it would do |
| `POST /ether/api/arr-integrations/{connection}/keep` | Has the server read. What was read before and not confirmed is forgotten |
| `POST /ether/api/arr-integrations/{connection}/keep/confirm` | Brings in what was read |
| `DELETE /ether/api/arr-integrations/{connection}/keep` | Ends it. What is kept by then stays |

Only a reading needs the connection to be switched on, and only that asks the server
anything. An import that was read goes on while its connection is off, can be confirmed and
ended then, and ends when the connection is deleted.

`state` is `none`, `reading`, `ready` or `running`; `off` is there, and true, while Keep is
off. `titles` is how many are still to do, `read` how many of them are read and `waits` how
many were put off because something did not answer; `waitsFor` names the accounts that
cannot be read among that. `noAdds` is there, and true, while no account takes adds: titles
that are not on the accounts wait then. What was read and not confirmed is forgotten after a
week.

A `ready` one has each title in one of six numbers: `films` and `shows` that are monitored
there, `unmonitored` ones with a file to look for, `idle` ones that are not monitored and
have none, `kept` ones (kept already, and left as they are) and `unrecognized` ones. Of the
first three it has `episodes` that are monitored, `files` of what is monitored that can be
looked for, `disk` (nothing tells where the file came from) and `unwanted` (files of what is
not monitored); an episode that is not recognized is in none of these. `historyCut` is there,
and true, if the server did not answer for all of its history and files may have no copy to
look for by that. `profiles` has the number of titles and the profile of the same name here,
but none if there is also one called `name (2)` or the like; its `name` is empty if the
server does not say it now. `choices` are the profiles here. `unknown` is how many titles are
not recognized or not all of them, with up to 200 in `leftOut`: each names up to 50
`episodes`, and `of` is how many there are. `cut` names accounts of which Ether does not see
all, by their kind or because their list goes on after what Ether reads of one. In a cluster
only the server that reads the accounts knows the latter; another names them once it has read
the account itself. The confirmation takes `{"profiles":{"4":"4K"},"disk":false}`: the
profile here for each there, where one that is left out gets the profile of the title's
library, and whether what is only on a disk is searched for too. A title is played by the
profile of its library in any case, with a search where its copy is not good enough for that
one.

- A copy is looked for by its torrent's hash, then by the folder it came from, then by its
  release's name. By a name only a file of exactly the same size counts, and if two torrents
  have one, neither does. Nothing is added or searched for by that. A copy that is found is
  kept whatever the profile says, unless its release is blocked or a pin excludes it.
- A copy is called by the server's name of its release if that says a quality, else by the
  name of the torrent, and never by that of one episode if it has more. What Ether knows
  already keeps its name.
- What is not found is missing like any other title. Films, and shows of which nothing is
  found, are kept a few at a time while little else is searched for. A show of which something
  is found is kept at once, and the seasons of a show then take their turn like those of any
  show.
- If a torrent has a file of exactly the size the server has, only that one is bound, also
  when its hash led to it.
- A link in the server's folders names a file too, where Ether maps those folders for the
  connection.
- An episode is recognized by its TVDB ID. Where one side has none it is recognized by its
  number and air date together; the date can be a day off if no other episode is of that day.
- While an episode of a show there is not recognized, episodes here that are out and have no
  counterpart there are switched off, as any of them can be that one.
- An account that is switched on and cannot be read is waited for until it can be, or until it
  is removed or the import is stopped. This holds for one that takes no adds, too. Titles that
  are found on another account go on.
- Anything else that fails ten times in a row ends the look for a title's copies: it is then
  missing like any other, or, if it cannot be kept at all, left out and named in the log. What
  stays unclear of single torrents does not keep the other copies of a show from being bound.
- The server's history is asked for three times where it does not answer, and then the import
  goes on with what it has.
- Of what is not monitored only the files that are found are kept, and exactly these: like a
  copy that a person picked, nothing better replaces one. If such a copy goes away
  before it is bound, its episode is switched off again, or its title not kept.
- A stopped import adds and searches nothing more. A show that is kept by then and not bound
  yet has its copies bound first; while Keep is off that waits, and the import is `running`
  until then.
- An episode that is only on a disk is switched off by itself in its show, unless `disk` is
  given. A later import does not change that, as the show is kept by then.
- Sonarr sets monitoring for each season, Keep for the show: with "monitor new seasons" on,
  episodes that come later to a season that is not monitored there are kept too.
- Import lists, tags, folders, naming, blocklists, delay profiles, indexers and minimum
  availability are not brought over.
- A second import brings in what is new.

## Calendar

`GET /ether/api/calendar/` returns the dated episodes, announced seasons and movies between two
days. An owner token needs full access, an administrator `library.view`. It asks no account or
indexer, and changes nothing: a look at the calendar makes nobody follow a show.

| Parameter | Meaning |
| --- | --- |
| `from`, `to` | Days as `YYYY-MM-DD`, at most 100 days; by default six weeks from a week ago |
| `viewer` | A viewer's ID, or left out for the household |
| `types` | `show` or `movie`, or left out for both |
| `movies` | `foryou` (default), `popular`, `watchlist` or `hidden` |
| `kept` | `only` for nothing but what is kept |
| `tz` | The time zone that says which day is today |

While Keep is on, and for a caller with `sources.view`, kept titles are included. They are on the
calendar of every viewer whose own limits allow them. The answer has `kept: true` when something
is kept at all, and an entry that is wanted kept has `kept` beside its `state`. `state` says
whether it is out and can be played, `kept` how Keep stands with it:

| `kept` | Meaning |
| --- | --- |
| `here` | An account holds its copy |
| `coming` | Being looked for, downloading, waiting, tried again by itself or not confirmed yet; also an episode that just aired |
| `missing` | Nothing was found, adding is off, nothing looks for it any more by itself, or it needs you |
| `unreleased` | Not released or not aired |

- An episode that its show does not want has no `kept`, nor has a title that has left its lists,
  even if a copy is still held.
- A kept movie stands once, at the day it is out at home, or in cinemas while that is not known
  or comes more than a year later.
  `release` is `digital` or `cinema`; it is left out when only a television date is known. It is
  included with `foryou` and with `kept=only`; `popular` and `watchlist` keep their meaning.
- An episode without a date of its own is on no day.
- `truncated` says that there may be more than the 2,500 entries of an answer. What is only kept
  makes room for what somebody follows.
- The entries can be two minutes old. `kept` is read for each answer.

## Manage viewers

These writes use a full owner API token. Paired MCP clients with full access
can request the same changes. Ether returns `pending_approval` with an
approval ID, and the owner approves or declines it in Ask Ether.

| Owner API request | JSON body | MCP tool |
| --- | --- | --- |
| `POST /ether/api/users/local` | `name`, `username`, `password` | `viewer_create` with `method: "local"` |
| `POST /ether/api/users/invite` | `display` (the viewer's name) | `viewer_create` with `method: "invite"` and `name` |
| `POST /ether/api/users/{id}/pause` | None | `viewer_deactivate` with `viewerId` |
| `POST /ether/api/users/{id}/resume` | None | `viewer_reactivate` with `viewerId` |

Both create routes and `viewer_create` accept optional `streamLimit`,
`allowedLibraries`, and `streamPreferences`. Use library IDs from
`POST /ether/api/libraries/list`. Omitting the list or sending an empty list
allows all libraries. Omitting the stream limit or setting it to zero uses
the server limit. Omit stream preferences to inherit them. When sending
`streamPreferences`, use the same fields as the Audio & subtitles settings
(`PUT /ether/api/stream-preferences/{user}`), including `subtitleMode` and
`subtitleStyle`.

The create routes return HTTP 201 and the new viewer's `id`. The invite
route also returns the private `url`. An optional `Idempotency-Key` of
32 random bytes encoded as hex lets a retry of the same invite request
recover the original response while the link is valid. For an MCP invite,
the link is shown to the owner once after approval in the console.

Pausing ends the viewer's sessions and blocks sign-in while preserving their
history and settings. Resuming removes the pause. Plex viewers still need an
active Plex share.

## Bulk collection actions

`POST /ether/api/collections/bulk` requires owner authentication. Send JSON
with an `action` of `delete` or `rebuild` and an array of
1–500 nonblank collection IDs from `POST /ether/api/collections/list`. Use strings
for both numeric collection IDs and built-in slugs.

```json
{"ids":["42","builtin-example"],"action":"delete"}
```

A valid request returns HTTP 200 and one result per supplied ID in input order.
Items are processed independently, so some can succeed even if others fail.

```json
{
  "results": [
    {"id":"42","ok":true},
    {"id":"builtin-example","ok":false,"reason":"conflict"}
  ]
}
```

Failure reasons are `not_found`, `conflict` (for example, deleting a built-in
or editing a collection that changed concurrently), `validation`, `timeout`,
and `internal`. Invalid requests return HTTP 400 before applying any actions.

Deleting an already absent collection or setting an existing collection to its
current publication state succeeds without changing it. A successful rebuild
result means the existing refresh scheduler accepted the request. Pending
rebuilds for the same collection are coalesced. A later rebuild request after
completion schedules another build.

## Viewer metadata language

`GET /ether/api/viewers/{id}/metadata-language` returns the language the viewer
reads titles and descriptions in as
`{"language":"pl-PL","serverLanguage":"en-GB"}`. An empty `language` follows
the server. `PUT` `{"language":"pl-PL"}` to the same path to change it, or
`{"language":""}` to clear it. Ether fetches the translations in the background
and shows the server's text where TMDB has none. Jellyfin and Emby apps use it.
Viewers can change their own at `/ether/api/me/metadata-language`.

## Viewer recommendation languages

`GET /ether/api/viewers/{id}/recommendation-languages` returns the viewer's
saved original-language preferences as `{"languages":["ko","es"]}`.
`PUT` to the same path replaces the list. Send an empty list to clear it.
Both methods require owner authentication. Ether gives each selected language
the same ranking boost the next time it rebuilds the viewer's recommendations.
