from __future__ import annotations

import asyncio
import hashlib
import logging
import os
import tempfile
import threading
import urllib.error
import urllib.request
from contextlib import asynccontextmanager, contextmanager
from pathlib import Path

from fastapi import FastAPI, HTTPException, Request

from audio import decode_pcm16
import pipeline
from pipeline import load_models, transcribe_pcm

logging.basicConfig(
    level=os.getenv("LOG_LEVEL", "info").upper(),
    format="%(asctime)s %(levelname)s %(name)s: %(message)s",
)
logger = logging.getLogger("aura-asr")

load_error: str | None = None
ready = False
process_lock = threading.Lock()

# One recording may not be larger than this (the API caps uploads at 512 MiB).
MAX_AUDIO_BYTES = int(os.getenv("MAX_AUDIO_BYTES", str(600 << 20)))
DOWNLOAD_TIMEOUT = float(os.getenv("AUDIO_DOWNLOAD_TIMEOUT", "60"))


def _load() -> None:
    global load_error, ready
    try:
        load_models()
        load_error = None
        ready = True
        logger.info("asr ready")
    except Exception as exc:
        load_error = str(exc)
        ready = False
        logger.exception("failed to load models")


@contextmanager
def temp_upload(suffix: str):
    # ffmpeg gets a real file: m4a/mp4 with the index at the end cannot be read from a pipe.
    tmp = tempfile.TemporaryDirectory(prefix="aura-asr-")
    try:
        yield Path(tmp.name) / f"upload{suffix or '.audio'}"
    finally:
        tmp.cleanup()


@asynccontextmanager
async def lifespan(_app: FastAPI):
    thread = threading.Thread(target=_load, name="load-models", daemon=True)
    thread.start()
    yield


app = FastAPI(title="aura-asr", lifespan=lifespan)


@app.get("/health")
def health():
    if load_error:
        raise HTTPException(status_code=503, detail=load_error)
    if not ready:
        raise HTTPException(status_code=503, detail="model not loaded")
    return {"status": "ok"}


@app.get("/progress")
def progress():
    """How far the transcription in flight has got. Polled by the API while it
    waits; answered from the event loop while the work runs in a thread."""
    return pipeline.progress.snapshot()


@app.post("/transcribe")
async def transcribe(request: Request):
    if load_error:
        raise HTTPException(status_code=503, detail=load_error)
    if not ready:
        raise HTTPException(status_code=503, detail="model not loaded")

    audio_url = None
    contents = b""
    if request.headers.get("content-type", "").split(";")[0].strip().lower() == "application/json":
        # The API sends a short-lived link; this service downloads the file itself.
        try:
            payload = await request.json()
            audio_url = str(payload["audio_url"])
            filename = str(payload.get("filename") or "audio")
        except (ValueError, KeyError, TypeError) as exc:
            raise HTTPException(status_code=400, detail="audio_url is required") from exc
        if not audio_url.startswith(("https://", "http://")):
            raise HTTPException(status_code=400, detail="audio_url must be http(s)")
    else:
        filename = request.headers.get("x-filename") or "audio"
        contents = await request.body()
        if not contents:
            raise HTTPException(status_code=400, detail="empty audio file")
    suffix = Path(filename).suffix or ".audio"

    if not process_lock.acquire(blocking=False):
        raise HTTPException(status_code=429, detail="asr is busy")
    pipeline.progress.start()
    try:
        if audio_url:
            return await asyncio.to_thread(_transcribe_url, filename, suffix, audio_url)
        return await asyncio.to_thread(_transcribe_bytes, filename, suffix, contents)
    except HTTPException:
        raise
    except Exception as exc:
        logger.exception("transcription failed")
        raise HTTPException(status_code=500, detail=str(exc)) from exc
    finally:
        pipeline.progress.finish()
        process_lock.release()


def _download(url: str, dest: Path) -> int:
    """Stream url into dest. 403/404 mean the link is gone (the recording is
    not retryable); anything else is a hiccup the API should retry (503)."""
    try:
        with urllib.request.urlopen(url, timeout=DOWNLOAD_TIMEOUT) as resp, open(dest, "wb") as out:
            size = 0
            while True:
                chunk = resp.read(1 << 20)
                if not chunk:
                    break
                size += len(chunk)
                if size > MAX_AUDIO_BYTES:
                    raise HTTPException(status_code=413, detail="audio is too large")
                out.write(chunk)
            return size
    except HTTPException:
        raise
    except urllib.error.HTTPError as exc:
        if exc.code in (400, 403, 404):
            raise HTTPException(status_code=422, detail=f"audio not found ({exc.code})") from exc
        raise HTTPException(status_code=503, detail=f"audio download failed ({exc.code})") from exc
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        raise HTTPException(status_code=503, detail=f"audio download failed: {exc}") from exc


def _transcribe_url(filename: str, suffix: str, url: str) -> dict:
    with temp_upload(suffix) as src:
        size = _download(url, src)
        if size == 0:
            raise HTTPException(status_code=400, detail="empty audio file")
        # The query string carries the signature; keep it out of the log.
        logger.info("asr request filename=%s bytes=%d source=%s", filename, size, url.split("?", 1)[0])
        pcm = decode_pcm16(src)
    return transcribe_pcm(pcm)


def _transcribe_bytes(filename: str, suffix: str, contents: bytes) -> dict:
    with temp_upload(suffix) as src:
        src.write_bytes(contents)
        logger.info(
            "asr request filename=%s bytes=%d sha256=%s",
            filename,
            len(contents),
            hashlib.sha256(contents).hexdigest()[:12],
        )
        pcm = decode_pcm16(src)
    return transcribe_pcm(pcm)
