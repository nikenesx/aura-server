-- upload_id is the S3 multipart upload id while status is 'uploading'; it is
-- NULL once the upload is complete. audio_bytes is the size the client declared
-- and complete checks against the object in S3.
ALTER TABLE appointments ADD COLUMN upload_id TEXT;
ALTER TABLE appointments ADD COLUMN content_type TEXT NOT NULL DEFAULT '';
