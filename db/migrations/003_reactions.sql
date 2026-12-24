-- The custom reactions: files of kind 'reaction'. The service runs this at every start, after 002:
-- it changes nothing once the kind is there.
--
-- What they are called is in reaction_images, a table of nerdz-api
-- (db/migrations/013_reactions.sql there), whose custom rows only this service writes.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT FROM pg_constraint
        WHERE conrelid = 'media'::regclass AND conname = 'media_kind_check'
        AND pg_get_constraintdef(oid) LIKE '%reaction%'
    ) THEN
        ALTER TABLE media DROP CONSTRAINT IF EXISTS media_kind_check;
        ALTER TABLE media ADD CONSTRAINT media_kind_check CHECK (kind IN ('image', 'video', 'avatar', 'reaction'));
    END IF;
END $$;
