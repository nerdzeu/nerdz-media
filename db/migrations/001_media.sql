-- The files uploaded to the bucket (nerdzeu/nerdz-media). The service runs this at every start,
-- as the nerdz user: it changes nothing once the table exists.
--
-- owner is a users.counter, without a foreign key: the files of a deleted user have to leave
-- the bucket first, and the service deletes them (and then their rows) by itself.
CREATE TABLE IF NOT EXISTS media (
    id          varchar(16) PRIMARY KEY,
    owner       bigint NOT NULL,
    kind        varchar(8) NOT NULL CHECK (kind IN ('image', 'video')),
    status      varchar(16) NOT NULL DEFAULT 'processing' CHECK (status IN ('processing', 'ready', 'failed', 'deleting')),
    error       text NOT NULL DEFAULT '',
    upload_size bigint NOT NULL,           -- the bytes uploaded: the daily quota counts these
    size        bigint NOT NULL DEFAULT 0, -- the bytes stored: the file, its poster and thumbnail
    width       integer NOT NULL DEFAULT 0,
    height      integer NOT NULL DEFAULT 0,
    duration    double precision NOT NULL DEFAULT 0, -- seconds, videos only
    created_at  timestamp without time zone NOT NULL DEFAULT timezone('utc'::text, now())
);

CREATE INDEX IF NOT EXISTS media_owner_created_at ON media (owner, created_at DESC, id DESC);
