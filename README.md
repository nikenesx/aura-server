# aura-server

Backend API for the Aura desktop application — processes veterinary appointment audio recordings. Recordings live in S3, everything else (clinics, accounts, appointments, transcripts, cards, audit log) in PostgreSQL.

## Requirements

For Docker (recommended locally): Docker Desktop with WSL2 and an NVIDIA GPU.

Without Docker: Go 1.26+, Python 3.12, ffmpeg, and a CUDA-capable PyTorch install.

## Quick start

Copy `.env.example` to `.env` and put `HF_TOKEN` there after accepting Hugging Face access for `pyannote/speaker-diarization-3.1` and `pyannote/segmentation-3.0`. On a 16 GB GPU also set `LLM_GPU_MEMORY_UTILIZATION` and `LLM_MAX_MODEL_LEN` (see "Appointment card"), or the `llm` container dies with "No available memory for the cache blocks".

```powershell
# Windows: Docker Desktop must be running, GPU enabled
.\scripts\run-docker.ps1
# .\scripts\run-docker.ps1 -Stop
```

Or:

```bash
cp .env.example .env
docker compose up --build -d --wait     # db, migrate (one-off), asr, llm, api
```

Then create a clinic and a doctor to sign in with (see "Database"):

```bash
docker compose run --rm --entrypoint /aura-admin api clinic create --name "Test clinic"
docker compose run --rm --entrypoint /aura-admin api user create --clinic <id> --username doctor --role owner
```

The API listens on `http://127.0.0.1:8080`. Go, Python, CUDA, ffmpeg, and models stay inside the images; model weights are cached in a Docker volume after the first start.

## Health check

```bash
curl http://localhost:8080/health
# {"status":"ok","db":"ok","asr":"ok","llm":"ok","s3":"ok"}
```

`llm` is `disabled` when `LLM_URL` is empty. `/health` answers `503` (`"status":"unavailable"`) when the database cannot be reached, and recovers on its own when it comes back.

## Transcribe

Recognition is async. Docker already starts the Python ASR worker (GigaAM + pyannote) and the Go API.

Without Docker, on the host GPU:

```powershell
.\scripts\setup-local-gpu.ps1
.\scripts\run-local.ps1
# .\scripts\run-local.ps1 -Stop
```

```bash
curl.exe -D - -F file=@recording.wav http://127.0.0.1:8080/v1/transcribe
# HTTP 202  {"job_id":"..."}

curl.exe -fsS http://127.0.0.1:8080/v1/transcribe/JOB_ID
```

```json
{
  "job_id": "...",
  "status": "done",
  "result": {
    "text": "что случилось с барсиком он не ест",
    "phrases": [
      {"text": "что случилось с барсиком", "start": 1.2, "end": 3.4, "speaker": "speaker_0"},
      {"text": "он не ест", "start": 3.8, "end": 5.1, "speaker": "speaker_1"}
    ]
  }
}
```

`status` is `queued`, `processing`, `done`, or `failed`. The job also carries `card_status` (see below). Jobs live in memory only.

## Appointment card

Once the transcript is done, the same job goes on to fill the appointment card with the local LLM ([T-lite-it-2.1-FP8](https://huggingface.co/t-tech/T-lite-it-2.1-FP8) in vLLM). The transcript is available as soon as it is ready; poll the card separately:

```bash
curl.exe -fsS http://127.0.0.1:8080/v1/transcribe/JOB_ID/card
```

```json
{
  "job_id": "...",
  "status": "done",
  "card": {
    "template": "vet_appointment_v1",
    "roles": {"speaker_0": "doctor", "speaker_1": "owner"},
    "sections": [
      {"title": "", "fields": [
        {"key": "pet_name", "title": "Питомец", "value": "Муся", "sources": [0]},
        {"key": "breed", "title": "Порода", "value": null, "sources": []}
      ]},
      {"title": "Рекомендации и назначения", "fields": [
        {"key": "recommendations", "title": "Рекомендации", "items": [
          {"text": "Преднизолон 5 мг в табл., по 1/2 табл. внутрь через день, 7 дней.", "sources": [12]}
        ]}
      ]}
    ],
    "text": "Ф.И.О. владельца: —\nПитомец: Муся\n..."
  }
}
```

- `status`: `queued`, `processing`, `done`, `failed` (with `error`), or `disabled` when no LLM is configured. A failed transcript fails the card too.
- `sources` are indices into `result.phrases` of the transcript, so the client can jump to the audio a value came from.
- Fields nobody mentioned are `null`; the model is told not to guess.
- `text` is the card laid out like the printed form.

The template (`internal/card/template.go`, `VetAppointment`) is a constant for now; templates will move to the database.

A card for a 5-minute appointment takes about 18 s on an RTX 4080 (~60 tokens/s). The first request after a restart is slower: vLLM compiles kernels for the new shapes.

The LLM runs in the `llm` compose service, started after ASR. vLLM does not run natively on Windows, so it runs in Docker even in local mode:

```powershell
.\scripts\run-local.ps1 -Llm   # ASR and the API on the host, vLLM in Docker
```

Without `-Llm` the API starts with no `LLM_URL` and cards are `disabled`. If the LLM is down, cards wait for it for up to 15 minutes before failing.

On a 16 GB card ASR and the LLM do fit, but only just, and the GPU starts paging to system RAM: generation drops from ~52 to ~10 tokens/s, and a card for a 5-minute appointment takes ~107 s instead of ~22 s. For anything but a plumbing check, run them one at a time (stop ASR, or give it `CUDA_VISIBLE_DEVICES=` to keep it on the CPU) and put this in `.env`:

```
LLM_GPU_MEMORY_UTILIZATION=0.85
LLM_MAX_MODEL_LEN=8192
```

24 GB has room for both: ASR takes about 3 GB and vLLM 14.4 GB at the default `0.6`.

The local scripts and the Compose stack both bind port 8080, so run one or the other: `docker compose down` before `run-local.ps1`.

To check card quality against a real recording:

```bash
cd asr && python bench.py recording.m4a --result result.json && cd ..
AURA_LLM_URL=http://127.0.0.1:8000 AURA_TRANSCRIPT=asr/result.json go test ./internal/card -run Live -v
```

**The card is a draft for the doctor to check, not a record to trust.** It holds only what was said: no conclusions, no diagnosis, prognosis or differential the doctor did not name. The model writes every value with the phrases it took it from, and `internal/card/support.go` keeps only what those phrases (or, when it cited the wrong ones, another phrase) carry:

- A value is checked piece by piece (split at `;`, `,`): at least half of a piece's words must be said near the cited phrases, and no more than half never said at all. "микоплазмоз, пневмоторакс, сердечная недостаточность" keeps only микоплазмоз when nothing else was named.
- Every number must have been said, in digits or words ("триста восемьдесят" is 380): a dose of 0,005 for a said 0,05 goes.
- Every name (a capitalised word: a drug, a food) must have been said, allowing one or two letters of speech-recognition slip ("Дексаметазон" for "Диксометазон"); "Тобекс", never said, goes.
- A prescription keeps its head (what is given) only if it was said, and loses the details that were not ("каждые 12 часов").
- Sources that count up (58, 59, … 70) are not citations.

What the guards do not catch: a said fact put in the wrong field, and a paraphrase that keeps the words but changes the meaning. The doctor checks either way.

To measure a prompt change, run the eval set (`TestEval` in `internal/card/eval_test.go`) on real appointments with checks for what must and must not be in the card and the laid-out template. The set holds client data and lives outside the repository.

So: full recordings give good drafts, partial ones give noise, and the doctor checks either way.

Pipeline: ffmpeg decodes to 16 kHz PCM in memory → pyannote finds who speaks when → speech is cut into chunks of one speaker each (up to ~22 s, cut in pauses) → GigaAM recognises the chunks in batches with word timestamps → each word goes to the speaker whose turn overlaps it most → consecutive words of one speaker become a phrase. `speaker_0` is whoever spoke first.

On an RTX 4080 a 60-minute two-speaker recording takes about 45 s (about 25 s with `DIAR_SEGMENTATION_STEP=0.2`); diarization is most of it.

### Card review

A button after the card is done. Built-in rules (weight or frequency not recorded) run even with the LLM off; the card is checked against the conversation without the model (a dose or a drug in the card nobody said). The model (`review_v4`) only picks which of a fixed list of questions matter for the complaint and were not discussed, and quotes where a prescription in the card differs from what the doctor said; the server checks both against the transcript. It gives no diagnoses and no opinion on the treatment: an 8B model's were more often noise than help. When the transcript does not fit the model, the model is not asked. It needs `LLM_URL`; settings are `REVIEW_*` below. API for the desktop app: [docs/card-review-api.md](docs/card-review-api.md).

### Benchmark and quality

```bash
cd asr
python bench.py recording.m4a --runs 2 --json run.json --result result.json --transcript result.txt
python bench.py recording.m4a --tile-minutes 60   # timing only: repeats the file to 60 min
python evaluate.py reference.json result.json     # WER, cpWER, DER against a hand-labelled reference
```

A reference is `{"segments": [{"start", "end", "speaker", "text"}]}`. Write numbers the way GigaAM does (digits), or WER counts the difference as errors.

## Patients and history

A repeat visit is short: the doctor and the owner do not say again what they settled last time. So the card and the error check are made knowing what the patient's earlier appointments said. The doctor picks the patient before the recording goes up (or leaves it as "new") and can change it on the appointment screen.

**Patients** are the clinic's own list (`patients`): pet name, species, breed, sex, birthday, owner. A recording started without a patient gets one from its finished card, so the next visit finds them by name; a name alone never joins two animals (the owner must match too), and a new patient is made instead.

**History** is gathered when the card is made, from two places, and kept with the appointment (`appointment_content.history`) so the doctor sees what was taken into account and the review works from the same facts:

- the patient's last 3 finished appointments in Aura (complaints, diagnosis, weight, recommendations from the card as the doctor last saw it);
- if the patient is tied to a VetManager pet and the clinic is connected, the last 5 medical cards from VetManager. A VetManager entry of a day that also has an Aura appointment is left out.

At most about 2,500 tokens of it go to the model, the oldest entries dropping first. If VetManager does not answer the history comes back `partial` and the card is made with what there is.

**How the model uses it.** The card prompt gets it as background only: it may explain "the same course as last time", but nothing is copied into the card's fields and nothing cites it as a source. The review prompt is told not to ask again for what is already on record (weight within a month, chronic illness, allergies, vaccination, earlier treatment); the "weight not recorded" rule is silent when a weight under 30 days old is in the history. If the prompt is too long for the model, the history is dropped before the transcript. A doctor can switch it off for one appointment (`use_history: false`).

**API** (all need a login):

| Request | Answer |
| --- | --- |
| `GET /v1/patients?query=` | the clinic's patients by pet name or owner, the latest seen first (`id`, `name`, `species`, `breed`, `owner_name`, `visits`, `last_visit_at`), then VetManager's pets that are not in Aura yet (`vm_pet_id`, no `id`; only for a query of 2+ characters). `"vetmanager":"unavailable"` when VetManager did not answer. No query lists the latest patients |
| `POST /v1/appointments` with `"patient": {"id"}` or `{"vm_pet_id"}`, and optional `"use_history"` | starts a recording of that patient; `null` or no patient is "new". The answer has `patient_linked` when a patient was named |
| `PUT /v1/appointments/{id}/patient` | `{"id"}`, `{"vm_pet_id"}` or `{}` for none, plus optional `"use_history"` (omitted keeps the choice). Gathers the history again; an unedited card is made again if the patient or the history changed (`card_regenerating`), an edited one is left alone |
| `GET /v1/appointments/{id}` | `patient_id`, `patient` (header), `use_history`, `history` (`items` newest first, `partial`) |

A VetManager pet becomes the clinic's patient the first time it is picked. If VetManager does not answer when a recording starts, the recording goes ahead with no patient (`patient_linked: false`); choosing a pet only VetManager knows answers `503 vetmanager_unavailable`. An unknown patient answers `404 patient_not_found`. Fields of the card filled from the patient's record carry `"origin": "patient"` (older cards: `"vetmanager"`) and no `sources`; editing one makes it the doctor's own. Searching is written to the audit log with the number of results, never the words.

### Connecting VetManager (optional)

Without it Aura works from its own appointments alone. A clinic that works in VetManager (the veterinary information system) can connect it for the older history and the patient search. Aura only reads; it writes nothing to VetManager and keeps no copy of its data except the patient's header once picked. Phones, addresses and balances are never read into Aura's types.

Per clinic the domain and the REST API key are stored, sealed with AES-256-GCM under `INTEGRATIONS_KEY` (never in plain text, never in logs or the audit log). On the server, with `INTEGRATIONS_KEY` set to the API's value (the clinic's admin makes the key in VetManager under Settings → Integration with services → Rest Api):

```bash
aura-admin vetmanager connect --clinic <clinic id> --domain medvezo52   # asks for the key; checks it before saving
aura-admin vetmanager disconnect --clinic <clinic id>                   # erases the stored key
```

**A doctor's own account.** Doctors of one clinic may work in different VetManager accounts. `--user <login>` instead of `--clinic` connects (or disconnects) one doctor's own account; it wins over the clinic's for that doctor, and the others keep the clinic's. Pet ids repeat between VetManager accounts, so a patient is known by the account (`patients.vm_domain`) and the pet's id in it; a doctor never gets history from a pet of someone else's account.

```bash
aura-admin vetmanager connect --user ivanova --domain other-clinic
aura-admin vetmanager disconnect --user ivanova
```

`--domain` is the clinic's name in VetManager (`medvezo52` for `medvezo52.vetmanager2.ru`). The server finds the real address through VetManager's own lookup and refuses hosts outside `vetmanager.ru`, `vetmanager2.ru` and `vetmanager.cloud`. A running API notices a change from the command line within a minute.

`go run ./cmd/vmcheck` (with `VM_DOMAIN`, `VM_API_KEY`) probes a clinic's VetManager and prints the shape of its answers, never the values. **Run it on a clinic that has medical cards before relying on the VetManager part of the history:** the field names of `MedicalCards` (`date_create`, `diagnos_text`, `diagnos`, `description`, `recomendation`, `weight`) were taken from VetManager's documentation, not yet checked against real records, and the reader (`Client.MedicalCards`) skips what it cannot make sense of.

## Settings and the clinic's card template

A clinic keeps its own card template (as in VetManager). When it is set, "copy the card" in the desktop app gives the card in the template's structure: the same sections in the same order. The template is one for the whole clinic and lives on the server (`clinic_settings`), so it is there after a new login or on another computer.

**Laying out.** A template is split into fields, by its `{{{textarea}}}`/`{{{textfield}}}` placeholders or, in a plain-text one, by its questions (`internal/card/parse.go`); the clinic's own words are never rewritten. The result is a document of blocks (`card.Doc`): the template's text before each answer, the answer, and the numbers of the transcript phrases it came from (`template_v9` in `internal/card/layout.go`).

- A field's question picks, in code, which card fields may answer it and what the answer must be about (`internal/card/layout_fields.go`). What the card already says goes into its field word for word, without the model.
- The model is asked only about the fields the card has nothing for, a dozen at a time, and its answers go through the same guards as the card. A ready choice («да/нет», «патология/норма») needs somebody to have spoken of the question; a measured value (ЧСС, ЧДД, temperature) needs its own word in what it cites.
- What no field took gets one more small call, in which the model only picks a field number. The rest is listed apart (`rest`), so the doctor sees what the template has no place for.
- Recommendations are only sorted into fields, never rewritten; those with no field go under «Другие рекомендации:».

The worker lays a card out as soon as it is made, and the result is kept per appointment (`template_texts`, `recommendation_texts`) until the template or the card's fields change. If the model does not answer, our own form comes back (`status: "failed"`): copying never fails because of a template. The doctor's edits of the blocks are saved with the card (`text_doc`, `recommendations_doc`); `Card.Effective` puts them back into the card's fields for the history, the review and the list of appointments.

**API** (all need a login):

| Request | Answer |
| --- | --- |
| `GET /v1/settings` | `last_name`, `first_name`, `card_template`, `card_template_updated_at`, `card_template_updated_by` |
| `PUT /v1/settings/profile` `{last_name, first_name}` | the doctor's own name (both required, up to 60 characters each); `display_name` becomes "last first" |
| `PUT /v1/settings/card-template` `{template}` | stores the clinic's template, up to 20,000 characters; an empty one removes it. Any doctor of the clinic may change it. Audited with its length, never its words |
| `POST /v1/appointments/{id}/template-text` | `{status, text, doc}`: `ready` (by the template), `no_template` or `failed` (our own form). `doc` is the text by blocks; `text` is for older apps |
| `POST /v1/appointments/{id}/recommendations-text` | the same for the recommendations template |

## Recordings in S3

Audio never passes through the API. The desktop app uploads it straight to the bucket in parts, and the ASR service downloads it by a temporary link.

1. `POST /v1/appointments` with JSON `{"filename", "size_bytes"}` → `201 {"id", "part_size", "part_count"}`; the appointment is `uploading` and hidden from the history.
2. `POST /v1/appointments/{id}/upload/parts` with `{"part_numbers": [1, 2, 3]}` → presigned `PUT` URLs. The client sends each part with a `Content-Length` and keeps the `ETag` header of the answer.
3. `GET /v1/appointments/{id}/upload` lists the parts S3 already has, to resume after a break.
4. `POST /v1/appointments/{id}/upload/complete` with `{"parts": [{"part_number", "etag"}]}` → `202`. The server checks the stored size against `size_bytes` (`422` on mismatch) and queues the appointment. Repeating the call is harmless.
5. `DELETE /v1/appointments/{id}/upload` cancels an unfinished upload.
6. `GET /v1/appointments/{id}/audio` answers `302` with a temporary S3 link (it supports Range, so the player can seek).

Posting a multipart `file` field to `POST /v1/appointments` still works for older clients; the server streams it into S3.

Check a bucket before first use (it writes only under `s3check/` and cleans up):

```bash
S3_ENDPOINT=... S3_BUCKET=... S3_ACCESS_KEY=... S3_SECRET_KEY=... go run ./cmd/s3check
```

## Database

PostgreSQL **18** (the newest major with a `.1` release: [versioning policy](https://www.postgresql.org/support/versioning/), 18.7 when this was written; 19 had only 19.0). Everything lives in the schema `aura`. The Go code uses `pgx/v5` with a connection pool; the schema is managed by [goose](https://github.com/pressly/goose) migrations in `internal/store/migrations/`, applied by `cmd/migrate`, never by the API. On start the API checks that the schema is at the version it was built for and refuses to run otherwise (`run migrate up`).

| Table | What it holds |
|---|---|
| `clinics`, `users` | Clinics and accounts. Roles: `owner`, `admin`, `doctor`. Accounts are switched off (`is_active`), never deleted |
| `sessions` | SHA-256 of the session token (`bytea`), expiry, IP, user agent |
| `appointments` | The narrow "hot" row: status, progress, S3 key, and the pet/owner/diagnosis columns of the history list |
| `appointment_content` | The heavy JSON: transcript, waveform, roles, the model's card and the doctor's card |
| `card_revisions` | Every edit of a card by a doctor |
| `audit_log` | Append-only trail: `login_ok`, `login_failed`, `logout`, `card_edit`, `card_regenerate`, `audio_access`, `upload_create`, `upload_complete`, account changes by the CLI |

### Local development

```bash
docker compose up -d --wait db     # or: make db-up
go run ./cmd/migrate up            # or: make migrate (DATABASE_MIGRATE_URL, see .env.example)
go run ./cmd/aura-admin clinic create --name "Test clinic"
go run ./cmd/aura-admin user create --clinic <id> --username doctor --name "Dr. Doctor" --role owner
make run
```

`scripts/run-local-api.ps1` does the first two steps itself. Local roles and passwords are created by `docker/postgres/init.sql` (every login role has the password `dev`; production uses peer authentication). Data lives in the `pg-data` volume: `docker compose down -v` wipes it.

`aura-admin` (instead of the old `useradd`) takes `DATABASE_URL`:

```
aura-admin clinic create --name NAME           aura-admin clinic list
aura-admin user create --clinic ID --username NAME --role owner|admin|doctor [--name DISPLAY] [--email EMAIL]
aura-admin user list [--clinic ID]             aura-admin user passwd USERNAME
aura-admin user disable|enable USERNAME        aura-admin sessions revoke USERNAME
```

Passwords (10 to 72 bytes) are read from the terminal without echo, or from stdin when piped, and never from a flag (flags end up in the shell history and `ps`). Every change is written to `audit_log` with `details.actor = "cli"`. Ten wrong passwords in a row lock an account for 15 minutes (the answer is the usual "invalid username or password"); a password change or `disable` ends all the user's sessions.

### Writing a migration

Add `internal/store/migrations/0000N_name.sql` in goose format (`-- +goose Up` / `-- +goose Down`). Rules:

- Forward only in practice: never edit a migration that has been applied anywhere.
- Never ship a destructive change (drop or rename a column or table, tighten a constraint on existing rows) in the same release as the code that needs it. First release: add the new thing and make the code work with both. Next release: remove the old one.
- Statements that need `CREATE`/`ALTER` run as `aura_migrator`, whose session is `aura_owner`, so the new tables get the right owner and `aura_app` gets its privileges by default privileges. A table `aura_app` must not change (like `audit_log`) needs an explicit `REVOKE` in the migration, guarded by `IF EXISTS (SELECT 1 FROM pg_roles ...)`.
- Run `go test ./...`: the tests apply all migrations to a real PostgreSQL.

### Roles and privileges

Defined in `deploy/postgres/roles.sql` (applied by `install-postgres.sh`, and by the tests and the compose init script, so they all see the same privileges).

| Role | Login | Can |
|---|---|---|
| `aura_owner` | no | owns the database and schema |
| `aura_migrator` | password (`/etc/aura/migrate.env`) | runs migrations (every session is `aura_owner`) |
| `aura_app` | peer: OS user `aura` via the unix socket, no password | SELECT/INSERT/UPDATE/DELETE on the tables; only INSERT and SELECT on `audit_log`; no DDL |
| `aura_readonly` | password (`/etc/aura/readonly.env`) | SELECT, without password hashes and sessions |

`pg_hba.conf` rejects everything not listed (`deploy/postgres/pg_hba.conf`). PostgreSQL listens on localhost and the unix socket only; port 5432 is not open in ufw.

### Production: PostgreSQL on the VPS

`deploy/install.sh` calls `deploy/postgres/install-postgres.sh` (idempotent): PGDG repository, `postgresql-18` by name (so `unattended-upgrades` brings minor releases only, never a new major), the config of `deploy/postgres/aura.conf` with memory sizes computed from the machine, roles, the migrator's password, pgBackRest, timers. `deploy/update.sh` builds `bin/migrate`, takes an incremental backup if a migration is pending, runs `migrate up`, and only then restarts the API; if either fails the old version keeps running.

First owner, on the server:

```bash
aura-admin clinic create --name "..."
aura-admin user create --clinic <id> --username ... --name "..." --role owner
```

(`/usr/local/bin/aura-admin` loads the API's `.env` and runs as the `aura` user.)

To look at the data from your laptop, through an SSH tunnel to the unix socket (the database is not reachable from outside):

```bash
ssh -L 5433:/var/run/postgresql/.s.PGSQL.5432 root@YOUR_VPS_IP
psql -h 127.0.0.1 -p 5433 -U aura_readonly aura     # password: /etc/aura/readonly.env
```

### Backups

pgBackRest, stanza `aura`, with continuous WAL archiving (loss of at most about a minute, point-in-time recovery):

- `repo1`: local disk `/var/lib/pgbackrest`, 2 full backups. Fast restore.
- `repo2`: S3 in a **separate bucket** `aura-pg-backups` with its own keys (not the recordings' ones), 4 full backups (about four weeks of recovery), AES-256 encrypted. Put the keys in `/etc/aura/backup.env` (`BACKUP_S3_KEY`, `BACKUP_S3_SECRET`, optionally `BACKUP_S3_BUCKET`, `BACKUP_S3_ENDPOINT`) and run `install-postgres.sh` again. The script prints the encryption key once, and keeps it in `/etc/pgbackrest/pgbackrest.conf` (mode 600). **Save that key in your password manager: without it the backups in S3 are useless.**
- Timers: full on Sunday 03:30, differential Monday to Saturday 03:30 (`aura-backup-*.timer`).
- `aura-backup-check.timer` runs hourly: `pgbackrest check`, the age of the newest backup (over 26 h is an alarm) and `archive-push` errors. Alarms go to Telegram through the bot of the landing page: put `TELEGRAM_BOT_TOKEN` and `TELEGRAM_CHAT_IDS` in `/etc/aura/alerts.env`. Also add `https://api.auravets.ru/health` to the landing page's external monitoring.

### Restoring after losing the VPS (target: 30 to 60 minutes)

1. New Debian/Ubuntu VPS, point the A record of `api.auravets.ru` at it, `ssh-copy-id`.
2. `./scripts/deploy.sh` installs everything, including an empty cluster and the roles. Stop the API: `systemctl stop aura-server`.
3. Put the old `/etc/aura/backup.env` (S3 keys) and the saved **encryption key** into `/etc/pgbackrest/pgbackrest.conf` (the `repo2-*` lines), as they were.
4. Restore into the empty cluster:

   ```bash
   systemctl stop postgresql@18-main
   rm -rf /var/lib/postgresql/18/main/*         # the cluster the installer just made
   sudo -u postgres pgbackrest --stanza=aura --repo=2 --delta restore                  # latest state, with all archived WAL
   # or to a point in time:  ... --type=time "--target=2026-12-05 14:30:00+03" --target-action=promote restore
   systemctl start postgresql@18-main
   ```

5. `sudo -u postgres pgbackrest --stanza=aura --repo=2 info`, then `bin/migrate status`, then `systemctl start aura-server`, `curl https://api.auravets.ru/health`. Issue TLS with `certbot --nginx -d api.auravets.ru --redirect`.
6. Take a fresh full backup: `/usr/local/sbin/aura-backup.sh full`.

Practise this: `sudo bash deploy/postgres/restore-drill.sh` restores the latest backup from repo2 into a throwaway cluster on port 5499 under `/tmp`, counts the rows of every table, compares the goose version with the live database and deletes the cluster. Run it by hand once a month and before every release that changes the schema.

## Admin dashboard and alerts

`https://api.auravets.ru/admin` shows, across all clinics:

- the servers: API (build and uptime), database, S3, ASR and LLM on the GPU server, and whether ASR is transcribing now;
- appointments: today, in the pipeline now, the last 7 days, a 30-day chart, average processing time, recording length and how long after the visit the recording was uploaded;
- the latest 50 appointments with their errors (metadata only, never a transcript or a card);
- clinics, and doctors: online now (the app pings every 45 s), the app's version and platform;
- the alerts below.

Access is one token, `ADMIN_TOKEN` in `.env` (`openssl rand -base64 32`), entered on the page; it gives a 7-day cookie. Changing the token signs everyone out. Without it there is no `/admin` at all.

The alerts run once a minute and go to Telegram when `TELEGRAM_BOT_TOKEN` and `TELEGRAM_CHAT_IDS` are set (otherwise they only show on the dashboard):

- a server (database, S3, ASR, LLM) has not answered for 5 minutes, repeated every 30 minutes, and when it is back;
- an appointment failed or got no card;
- an appointment in the pipeline has not moved for 30 minutes;
- a summary of the day at 20:00 Moscow time.

Processing time, the recording time and the app's version are recorded from migration 00010 on: older appointments and older apps show a dash.

## Configuration

| Variable        | Default                         | Description                          |
|-----------------|---------------------------------|--------------------------------------|
| `HTTP_ADDR`     | `:8080`                         | HTTP listen address                  |
| `DATABASE_URL`  | required                        | PostgreSQL DSN of the API. Production: `postgres:///aura?host=/var/run/postgresql&user=aura_app`; local: `postgres://aura_app:dev@127.0.0.1:5432/aura?sslmode=disable` |
| `DB_MAX_CONNS`  | `10`                            | Pool size                            |
| `DATABASE_MIGRATE_URL` | required by `cmd/migrate` | DSN of `aura_migrator`; never given to the API |
| `SESSION_TTL`   | `720h`                          | Lifetime of a login session          |
| `INTEGRATIONS_KEY` | empty                        | base64 of 32 bytes (`openssl rand -base64 32`); encrypts clinics' VetManager API keys. Empty disables the integration |
| `LOG_LEVEL`     | `info`                          | Log level                            |
| `ADMIN_TOKEN`   | empty (no dashboard)            | Token for `/admin`, at least 24 characters |
| `ADMIN_INSECURE_COOKIE` | `false`                 | Let the admin cookie go over plain HTTP; only for a local run |
| `TELEGRAM_API_URL` | `https://api.telegram.org` | Where the bot API is reached: a relay when the hosting blocks Telegram |
| `TELEGRAM_BOT_TOKEN` / `TELEGRAM_CHAT_IDS` | empty | Bot and comma-separated chats or channels (`-100…`) for alerts; with one of them missing the alerts only show on the dashboard |
| `ASR_URL`       | `http://127.0.0.1:8090`         | Python ASR worker                    |
| `MAX_UPLOAD_BYTES` | `536870912`                  | Upload size limit                    |
| `ASR_TIMEOUT`   | `30m`                           | Worker timeout                       |
| `S3_ENDPOINT`   | required                        | S3 endpoint, e.g. `https://s3.twcstorage.ru` |
| `S3_REGION`     | `ru-1`                          | S3 region                            |
| `S3_BUCKET`     | required                        | Bucket with recordings (private)     |
| `S3_ACCESS_KEY` / `S3_SECRET_KEY` | required      | Bucket credentials; keep them out of git |
| `S3_PREFIX`     | empty                           | Key prefix, `dev/` locally, `prod/` in production |
| `S3_PATH_STYLE` | `true`                          | Path-style addressing                |
| `UPLOAD_PART_SIZE` | `16777216`                   | Multipart piece size in bytes (min 5 MiB) |
| `UPLOAD_TTL`    | `24h`                           | Idle unfinished uploads are aborted after this |
| `AUDIO_URL_TTL` | `15m`                           | Lifetime of the player's download link |
| `ASR_AUDIO_URL_TTL` | `2h`                        | Lifetime of the link given to ASR    |
| `ASR_WAIT_MAX`      | unset (wait forever)        | How long a recording waits for an unreachable ASR (GPU server off) before it fails |
| `REVIEW_ENABLED`    | `true`                      | The card review button (also needs `LLM_URL`) |
| `REVIEW_CLINICS`    | empty (every clinic)        | Comma-separated clinic ids: limit reviews to a pilot |
| `REVIEW_WAIT_MAX`   | `10m`                       | How long a review waits for an unreachable LLM before it shows the built-in checks only |
| `REVIEW_MAX_PROMPT_TOKENS` | `20000`              | Longer prompts leave the transcript out; about `5000` for `LLM_MAX_MODEL_LEN=8192` |
| `UPLOAD_PART_URL_TTL` | `1h`                      | Lifetime of a part's upload link     |
| `HF_TOKEN`      |                                 | Hugging Face token for pyannote      |
| `GIGAAM_MODEL`  | `v3_e2e_rnnt`                   | GigaAM checkpoint                    |
| `DIAR_SPEAKERS` | `2`                             | Expected speakers; `auto` to detect  |
| `DIAR_MODEL`    | `pyannote/speaker-diarization-3.1` | Diarization pipeline; `pyannote/speaker-diarization-community-1` is worth comparing on real recordings |
| `DIAR_SEGMENTATION_STEP` | `0.1`                  | Window step as a share of the window; `0.2` is ~2x faster |
| `DIAR_SEGMENTATION_BATCH` | from model config     | pyannote segmentation batch size     |
| `DIAR_EMBEDDING_BATCH` | from model config        | pyannote embedding batch size; larger does not speed it up but costs VRAM |
| `ASR_BATCH_SIZE` | `16`                           | GigaAM chunks per batch              |
| `LLM_URL`       | empty (cards disabled)          | OpenAI-compatible server for cards; `http://llm:8000` in Compose |
| `LLM_MODEL`     | `t-lite`                        | Served model name                    |
| `LLM_TIMEOUT`   | `5m`                            | One card request                     |
| `VLLM_TAG`      | `v0.29.0`                       | vLLM image tag (Compose)             |
| `LLM_HF_MODEL`  | `t-tech/T-lite-it-2.1-FP8`      | Model the `llm` service loads (Compose) |
| `LLM_GPU_MEMORY_UTILIZATION` | `0.6`              | Share of the whole GPU vLLM may take (Compose); ~0.7 on 16 GB cards |
| `LLM_MAX_MODEL_LEN` | `32768`                     | Context length (Compose); a 60-minute transcript is ~20–30k tokens |

## Commands

```bash
make run        # start the Go API on the host
make build      # build bin/api, bin/migrate, bin/aura-admin
make test       # run tests (needs Docker for testcontainers, or TEST_DATABASE_URL)
make db-up      # start the local PostgreSQL
make migrate    # apply migrations to it
make lint       # run golangci-lint (requires golangci-lint)
make docker-up  # build and start API + ASR in Docker
make docker-down
make deploy     # rsync sources, build on the VPS, restart systemd
```

## Production (VPS + nginx)

DNS for `api.auravets.ru` must already point at the VPS. The Go process listens on `127.0.0.1:8080`; nginx terminates HTTP/TLS and reverse-proxies to it.

### 1. SSH access

```bash
ssh-copy-id root@YOUR_VPS_IP
```

### 2. Deploy config on your laptop

```bash
cp deploy/deploy.env.example deploy.env
```

Set `DEPLOY_HOST` to `api.auravets.ru` or the VPS IP if SSH should not rely on DNS.

### 3. First deploy (and every later update)

```bash
./scripts/deploy.sh
# or: make deploy
```

The first run installs Go, nginx, certbot, PostgreSQL (see "Database"), a systemd unit (`aura-server` as user `aura`), and an nginx site. Later runs rsync the tree (they do not overwrite `/opt/aura-server/.env`), run `go build` on the server, apply the migrations and restart systemd.

Production env lives at `/opt/aura-server/.env` (`HTTP_ADDR=127.0.0.1:8080`).

### 4. TLS

On the VPS, after nginx is serving port 80:

```bash
ssh root@YOUR_VPS_IP 'certbot --nginx -d api.auravets.ru --redirect'
```

Then:

```bash
curl -fsS https://api.auravets.ru/health
# {"status":"ok","db":"ok",...}
```

Do not copy `deploy/nginx.conf` over the live site after certbot — certbot amends that file. Re-running `install.sh` leaves an existing TLS site alone.

### Useful commands on the VPS

```bash
systemctl status aura-server
journalctl -u aura-server -f
nginx -t && systemctl reload nginx
```
