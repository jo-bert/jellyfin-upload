# Jellyfin Shared Media Uploader

A macOS uploader for a Jellyfin library. The Go API authenticates against Jellyfin, checks that the expected writable media volume is mounted, and validates each video with `ffprobe` before saving it. The browser UI uses plain HTML, CSS, and JavaScript. It adds no frontend dependencies or build step.

## AI disclosure

This revision was developed with AI assistance. AI contributed to the frontend redesign, Go API split, tests, and documentation, including the Postman collection. Review the source and test it in your environment before deploying it.

## Run it

Requirements: Go 1.25 or newer, macOS, `ffprobe`, a reachable Jellyfin HTTP server on loopback, and a writable mounted volume. Create `Shared Media` and `.jellyfin-upload-staging` on that volume, and place the volume's UUID (from `diskutil info`) in a local text file. Use an allowlist of non-admin Jellyfin usernames, not passwords.

```sh
go build -o jellyfin-upload .
JELLYFIN_UPLOAD_USERS=viewer ./jellyfin-upload \
  -media-mount /Volumes/Media \
  -jellyfin-port 8096 \
  -web-dir ./web \
  /path/to/volume-uuid.txt
```

Open `http://127.0.0.1:18768/upload`. Omit `-web-dir` to run only the API. To host the frontend independently, serve the contents of `web/` at `/upload` and `/upload/`, and reverse-proxy `/upload/api/` to the Go server on the **same origin**. Preserve the `/upload` prefix in upstream requests. For Tailscale Serve, which strips the mounted path, route `--set-path=/upload` to `http://127.0.0.1:18768/upload` rather than to the bare port. Use HTTPS for remote access; keep the API listener on loopback behind the proxy. The production UI and API need no cross-origin access.

## REST API

| Request | Authentication | Result |
|---|---|---|
| `GET /upload/api/storage` | None | `204` when ready, `503` when offline or unwritable |
| `POST /upload/api/videos` | HTTP Basic with an authorized Jellyfin account | `201` with `{"path":"Season 01/Episode 01.mp4"}` |

The upload body is the raw video, not multipart. Send `Content-Type: application/octet-stream`, a `Content-Length` (set by the client), and `X-Filename` with the relative path encoded once, e.g. `Season%2001%2FEpisode%2001.mp4`. The server accepts one upload at a time, up to 12 GiB per video, and won't overwrite an existing file. Errors are JSON, for example `{"error":"Another upload is in progress. Try again when it finishes."}`. Common responses: `401` for sign-in rejected, `409` for a conflicting destination, `413` for size, `415` for the wrong media type, `422` for invalid video, `429` for an upload in progress, and `507` for insufficient space.

### Try it in Postman

1. Import [`jellyfin-upload.postman_collection.json`](jellyfin-upload.postman_collection.json).
2. Set the collection's `baseUrl` to the uploader origin, including its port but **without** `/upload` or a trailing slash. For remote use, connect to the appropriate tailnet first.
3. Create a local Postman environment with `jellyfinUsername` and a sensitive `jellyfinPassword`; leave shared values empty. Select that environment without exporting or sharing the credentials.
4. Run **Check storage** (expect `204`). In **Upload a video**, choose a local video under **Body → binary**, and set `X-Filename` to an unused relative path (encoded as above). Send once; a second upload to the same path returns `409`. These requests can write media to the target library, so use a test file and a destination you control.
