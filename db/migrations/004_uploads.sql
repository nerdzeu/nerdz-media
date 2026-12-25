-- What every user uploaded in the last 24 hours, for the daily limits: the rows stay when the files
-- are deleted, and the service deletes them after a day. The service runs this at every start.
DO $$
BEGIN
    IF to_regclass('media_uploads') IS NULL THEN
        CREATE TABLE media_uploads (
            media text PRIMARY KEY, -- the id of the file, that may be gone
            owner bigint NOT NULL,
            size bigint NOT NULL,
            created_at timestamp without time zone NOT NULL DEFAULT timezone('utc', now())
        );
        CREATE INDEX media_uploads_owner ON media_uploads (owner, created_at);
        INSERT INTO media_uploads (media, owner, size, created_at)
        SELECT id, owner, upload_size, created_at FROM media
        WHERE created_at > timezone('utc', now()) - INTERVAL '1 day';
    END IF;
END $$;
