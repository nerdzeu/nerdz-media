-- The profile pictures: files of kind 'avatar'. The service runs this at every start, after 001:
-- it changes nothing once the kind is there.
--
-- Which file is the picture of a user is users.avatar, a column of nerdz-api
-- (db/migrations/012_avatars.sql there), written by this service only.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT FROM pg_constraint
        WHERE conrelid = 'media'::regclass AND conname = 'media_kind_check'
        AND pg_get_constraintdef(oid) LIKE '%avatar%'
    ) THEN
        ALTER TABLE media DROP CONSTRAINT IF EXISTS media_kind_check;
        ALTER TABLE media ADD CONSTRAINT media_kind_check CHECK (kind IN ('image', 'video', 'avatar'));
    END IF;
END $$;
