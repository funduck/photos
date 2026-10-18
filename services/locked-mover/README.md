# locked-mover

Move a photo to the Immich **Locked folder**, and this service also moves its file:

1. It moves the file into `$STORAGE_DIR/<User>/Locked/`, keeping the rest of the path: `Oleg/pixel/x.jpg` becomes `Oleg/Locked/pixel/x.jpg`. A file already in a `Locked/` folder is left alone.
2. Immich imports the file again from its new path, as a new asset.
3. The service puts the new asset in the **Locked folder**, behind the PIN.
4. The old asset goes away by itself. With the library file watcher on (as in production), Immich deletes its row as soon as the file moves. Otherwise the scan takes it offline and into the trash, and emptying the trash removes it. Either way its file is already at the new path.

The service keeps track of each locked asset it has seen in a SQLite state DB on the `locked_mover` named volume, keyed by **job name + old asset ID**.

## What to expect
* **It hides photos in Immich, not in the backup.** `Locked/` is a normal folder: `rclone-s3-sync` backs it up, and anyone with access to `$STORAGE_DIR` sees it.
* **To Immich, the moved file is new.** Faces, edits, favourites and album membership are lost.
* **The new asset is briefly visible.** It is on the timeline from the scan until the lock, usually less than a minute.
* **Live photos with a separate video file (iPhone HEIC + MOV) are skipped,** because the video would be left behind. Motion photos with the video inside the file (Pixel `.MP.jpg`) are moved: Immich extracts the video again from the moved file. So are files directly in `$STORAGE_DIR`, outside a user's folder. `-report` lists every skip.
* **Deleting a photo from the Locked folder deletes its file.** Select it and choose Delete, and Immich deletes it at once, file and all. If you open it and delete it from the photo viewer, Immich puts it in the trash instead. The Trash page doesn't show locked photos, so it would sit there unseen until the trash is emptied. The service deletes that file, and its `.xmp` sidecar, once the photo has been in the trash for `trash_delay` (default 1h). Only files in a `Locked/` folder are deleted. A trashed locked photo anywhere else is left alone and listed by `-report`. The S3 backup keeps its copy (`rclone copy` never deletes), and Immich's thumbnails of it stay in `$IMMICH_DIR`.
* **Unlocking is not undone.** If you take a moved photo out of the Locked folder, it stays in `Locked/` on disk, and the service leaves it alone.
* **The original stays on the phone and in the syncthing temp folder.** Ingest won't copy it back.
* **It never overwrites.** If the target name is taken, the file gets `-<asset ID prefix>` before its extension. It also skips the pass if `$STORAGE_DIR` looks empty (volume not mounted).

## Why it works this way
* **An API key can't see locked assets** (Immich v3.3.1 checks `hasElevatedPermission`, which only a PIN session has). So the service finds them in Immich's Postgres instead, as a role that can only read the `asset` table. For the same reason it saves the new asset's ID before locking it, and it can't delete an asset through Immich: it deletes the file and lets Immich notice.
* **The folder is not hidden** (`.locked`): Immich scans external libraries with `includeHidden: false`, so it would never import the moved file.
* **One scan for all moves.** Each pass moves every due file, then scans the library once (admin key), waits until the `library`, `sidecar` and `metadataExtraction` queues have drained, and then locks.

## Each pass, per job
A row goes `discovered → moved → imported → done`, or `skipped`. Each step is retried with exponential backoff and parked after `max_attempts`.

1. **Discover.** List the library's locked assets that are not in the trash and not in a `Locked/` folder. New ones get a row with their target path, so a crash resumes with the same target. If no key belongs to the asset's owner, it is not recorded and is picked up once a key is added.
2. **Move.** Rename the file, after checking it is still locked. If the file is already at the target, an earlier rename was cut short.
3. **Import.** Scan, wait, then find the new asset by path and save its ID. It also checks that the old asset went offline, and notes it if not.
4. **Lock.** `PUT /api/assets {visibility: locked}` with the owner's key.

Trashed locked photos are handled separately, right after discovery. A pass lists those that have been in the trash for `trash_delay` and are still online. It checks each one is still in the trash, then deletes its file, sidecars and, if that is also in `Locked/`, a live photo's video. Each is recorded once (`deleted` or `left`) in the same state DB. Immich's library watcher then drops the row; without a watcher, the next scan takes it offline.

## Setup
1. **DB role.** Pick a password, put it in the root `.env` as `LOCKED_MOVER_DB_PASSWORD`, and create the role once:
   ```sh
   LOCKED_MOVER_DB_PASSWORD=... services/locked-mover/db-role.sh immich_postgres
   ```
   The role can only `SELECT` from `asset`. The service refuses to start with a role that can write. A restore that recreates the table drops the grant: run the script again.
2. **API keys** (Account Settings → API Keys):
   - `LOCKED_MOVER_ADMIN_API_KEY`: an admin's key with `library.read`, `library.update` and `queue.read`.
   - `LOCKED_MOVER_API_KEY_OLEG` / `_KATE`: one key per account whose photos are moved, with `user.read` and `asset.update`.
   
   `docker-compose.yml` passes exactly these variables. For another account, add a line there and in `api_keys`.
3. `cp config.example.yaml config.yaml` (gitignored) and list one job per external library. Do this before the first `up`: if the file is missing, compose creates a directory in its place.
4. Add `locked-mover` to `COMPOSE_PROFILES` in `.env`. Run `docker compose up -d --build locked-mover`, then read the log: dry run lists what it would move and changes nothing, not even state.
5. Set `dry_run: false` in `config.yaml` and run `docker compose restart locked-mover`.

## Operating it
```sh
docker compose logs -f locked-mover
docker compose run --rm locked-mover -once                    # one pass now
docker compose run --rm locked-mover -once -dry-run=false     # one real pass, config unchanged
docker compose run --rm locked-mover -report                  # totals, failures, skips
```

## Development
`make check` (fmt, vet, test). The tests run the whole pass against a fake Immich (asset table, scan, lock) over a temp directory (`src/pass_test.go`).
