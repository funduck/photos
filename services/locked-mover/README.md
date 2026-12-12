# locked-mover

Keeps each user's `Locked/` folder on disk and the Immich **Locked folder** the same. The folder on disk is the source of truth. Two independent loops do the work:

* **Move loop** (every `poll_interval`). You move a photo to the Locked folder in Immich, and the service moves its file into `$STORAGE_DIR/<User>/Locked/`, keeping the rest of the path: `Oleg/pixel/x.jpg` becomes `Oleg/Locked/pixel/x.jpg`. Immich imports the file again from its new path, as a new asset. The old asset goes away by itself. With the library file watcher on (as in production), Immich deletes its row as soon as the file moves. Otherwise the scan the service queues takes it offline and into the trash.
* **Lock loop** (every `lock_interval`, 1m by default). Every asset whose file is in a user's `Locked/` folder is put in the Locked folder, behind the PIN. That covers files the move loop put there and files you put there yourself.

The move loop keeps track of each locked asset it has seen in a SQLite state DB on the `locked_mover` named volume, keyed by **job name + old asset ID**. The lock loop keeps no state.

## What to expect
* **It hides photos in Immich, not in the backup.** `Locked/` is a normal folder: `rclone-s3-sync` backs it up, and anyone with access to `$STORAGE_DIR` sees it.
* **To Immich, the moved file is new.** Faces, edits, favourites and album membership are lost.
* **A new file in `Locked/` is briefly visible.** It is on the timeline from its import until the next lock check, at most `lock_interval`. That goes for a moved file and for one you dropped there.
* **Live photos with a separate video file (iPhone HEIC + MOV) are skipped,** because the video would be left behind. Motion photos with the video inside the file (Pixel `.MP.jpg`) are moved: Immich extracts the video again from the moved file. So are files directly in `$STORAGE_DIR`, outside a user's folder. `-report` lists every skip.
* **Deleting a photo from the Locked folder deletes its file.** Select it and choose Delete, and Immich deletes it at once, file and all. If you open it and delete it from the photo viewer, Immich puts it in the trash instead. The Trash page doesn't show locked photos, so it would sit there unseen until the trash is emptied. The service deletes that file, and its `.xmp` sidecar, once the photo has been in the trash for `trash_delay` (default 1h). Only files in a `Locked/` folder are deleted. A trashed locked photo anywhere else is left alone and listed by `-report`. The S3 backup keeps its copy (`rclone copy` never deletes), and Immich's thumbnails of it stay in `$IMMICH_DIR`.
* **To unlock a photo, move its file out of `Locked/`.** If you unlock it in Immich, the lock loop locks it again within `lock_interval`.
* **The original stays on the phone and in the syncthing temp folder.** Ingest won't copy it back.
* **After a reboot it waits for Immich.** If the database isn't reachable yet, the service waits for it instead of exiting, and logs `immich db reachable` when it gets through. A pass that fails because the Immich server isn't up yet is retried on the next tick: within a minute for the lock loop, within `poll_interval` for the move loop. The first one that works logs `pass works again` or `lock pass works again`. A pass with nothing to do logs nothing, so the log would otherwise end on the error.
* **It never overwrites.** If the target name is taken, the file gets `-<asset ID prefix>` before its extension. It also skips the pass if `$STORAGE_DIR` looks empty (volume not mounted).

## Why it works this way
* **An API key can't see locked assets** (Immich v3.3.1 checks `hasElevatedPermission`, which only a PIN session has). So the service finds them in Immich's Postgres instead, as a role that can only read the `asset` table. For the same reason it can't delete an asset through Immich: it deletes the file and lets Immich notice.
* **The folder is not hidden** (`.locked`): Immich scans external libraries with `includeHidden: false`, so it would never import the moved file.
* **Two loops, not one chain.** The move loop does not wait for Immich to import what it moved, and the lock loop does not care how a file got into `Locked/`. Each pass of the move loop queues one library scan for all its moves and returns.

## Each pass, per job
**Move loop.** A row goes `discovered → done`, or `skipped`. A failed move is retried with exponential backoff and parked after `max_attempts`.

1. **Discover.** List the library's locked assets that are not in the trash and not in a `Locked/` folder. New ones get a row with their target path, so a crash resumes with the same target. If no key belongs to the asset's owner, it is not recorded and is picked up once a key is added: the lock loop could not lock the new asset.
2. **Move.** Rename the file, after checking it is still locked. If the file is already at the target, an earlier rename was cut short.
3. **Scan.** Queue one library scan for all the moves (admin key), without waiting for it.

**Lock loop.** List the library's assets in a user's `Locked/` folder that are on the timeline or archived, not trashed and not offline. A live photo's video part is hidden, and stays so. Lock them with one `PUT /api/assets {visibility: locked}` per owner, with the owner's key. An asset whose owner has no key is logged once and left.

Trashed locked photos are handled by the move loop, right after discovery. A pass lists those that have been in the trash for `trash_delay` and are still online. It checks each one is still in the trash, then deletes its file, sidecars and, if that is also in `Locked/`, a live photo's video. Each is recorded once (`deleted` or `left`) in the same state DB. Immich's library watcher then drops the row; without a watcher, the next scan takes it offline.

## Setup
1. **DB role.** Pick a password, put it in the root `.env` as `LOCKED_MOVER_DB_PASSWORD`, and create the role once:
   ```sh
   LOCKED_MOVER_DB_PASSWORD=... services/locked-mover/db-role.sh immich_postgres
   ```
   The role can only `SELECT` from `asset`. The service refuses to start with a role that can write. A restore that recreates the table drops the grant: run the script again.
2. **API keys** (Account Settings → API Keys):
   - `LOCKED_MOVER_ADMIN_API_KEY`: an admin's key with `library.read` and `library.update`.
   - `LOCKED_MOVER_API_KEY_OLEG` / `_KATE`: one key per account whose photos are moved and locked, with `user.read` and `asset.update`.
   
   `docker-compose.yml` passes exactly these variables. For another account, add a line there and in `api_keys`.
3. `cp config.example.yaml config.yaml` (gitignored) and list one job per external library. Do this before the first `up`: if the file is missing, compose creates a directory in its place.
4. Add `locked-mover` to `COMPOSE_PROFILES` in `.env`. Run `docker compose up -d --build locked-mover`, then read the log: dry run lists what it would move and lock (each photo once) and changes nothing, not even state.
5. Set `dry_run: false` in `config.yaml` and run `docker compose restart locked-mover`.

## Operating it
```sh
docker compose logs -f locked-mover
docker compose run --rm locked-mover -once                    # one pass of each loop now
docker compose run --rm locked-mover -once -dry-run=false     # one real pass, config unchanged
docker compose run --rm locked-mover -report                  # totals, failures, skips
```

## Development
`make check` (fmt, vet, test). The tests run both loops against a fake Immich (asset table, scan, lock) over a temp directory (`src/pass_test.go`, `src/lock_test.go`).
