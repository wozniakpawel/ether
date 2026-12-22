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
