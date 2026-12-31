-- Schema for every table the mysql package uses, for MySQL 5.7 and later.
-- It is idempotent: apply it with your migrations, or once at startup
-- through mysql.CreateTables.
--
-- Names, keys, owners and IDs are VARBINARY, so they compare byte by byte,
-- as in Go. Every VARCHAR collation of MySQL 5.7, utf8mb4_bin included,
-- ignores trailing spaces, which would make "order-1" and "order-1 " one
-- stream. Times are Unix time: nanoseconds in occurred_at, milliseconds by
-- the database clock elsewhere.

-- Event store: the global log. id is the global position. The payload and
-- metadata are the encoded bytes: a JSON column would reorder keys and
-- round long numbers.
CREATE TABLE IF NOT EXISTS events (
    id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    event_id        CHAR(36)        NOT NULL,
    stream_id       VARBINARY(512)  NOT NULL,
    stream_position BIGINT UNSIGNED NOT NULL,
    event_type      VARBINARY(255)  NOT NULL,
    payload         LONGBLOB        NOT NULL,
    metadata        LONGBLOB        NOT NULL,
    occurred_at     BIGINT          NOT NULL,
    correlation_id  VARBINARY(255)  NOT NULL DEFAULT '',
    causation_id    VARBINARY(255)  NOT NULL DEFAULT '',
    PRIMARY KEY (id),
    UNIQUE KEY events_stream_position (stream_id, stream_position),
    KEY events_correlation (correlation_id, id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;

-- The one row every append locks until it commits, so events become
-- visible in id order.
CREATE TABLE IF NOT EXISTS event_append_lock (
    id TINYINT UNSIGNED NOT NULL,
    PRIMARY KEY (id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;

INSERT IGNORE INTO event_append_lock (id) VALUES (1);

-- Projections: one row per segment of each projection (checkpoint, claim
-- with epoch, heartbeat and its own ttl, status).
CREATE TABLE IF NOT EXISTS projection_segments (
    name         VARBINARY(255)  NOT NULL,
    segment      INT             NOT NULL,
    position     BIGINT UNSIGNED NOT NULL DEFAULT 0,
    version      INT             NOT NULL DEFAULT 0,
    replay_until BIGINT UNSIGNED NOT NULL DEFAULT 0,
    fingerprint  VARCHAR(255)    NOT NULL DEFAULT '',
    phase        VARCHAR(16)     NOT NULL DEFAULT 'starting',
    head         BIGINT UNSIGNED NOT NULL DEFAULT 0,
    last_error   MEDIUMTEXT      NULL,
    owner        VARBINARY(255)  NULL,
    epoch        BIGINT UNSIGNED NOT NULL DEFAULT 0,
    heartbeat    BIGINT          NOT NULL DEFAULT 0,
    ttl_ms       BIGINT          NOT NULL DEFAULT 15000,
    PRIMARY KEY (name, segment)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;

-- Rebuild requests per projection: requested counts RequestRebuild calls,
-- done the ones a Reset has served, and failed the last one a rebuild
-- failed to serve, with its error.
CREATE TABLE IF NOT EXISTS projection_rebuilds (
    name      VARBINARY(255)  NOT NULL,
    requested BIGINT UNSIGNED NOT NULL DEFAULT 0,
    done      BIGINT UNSIGNED NOT NULL DEFAULT 0,
    failed    BIGINT UNSIGNED NOT NULL DEFAULT 0,
    error     MEDIUMTEXT      NULL,
    PRIMARY KEY (name)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;

-- The live instances of each projection, to spread its segments over:
-- one row per instance, refreshed by its heartbeat.
CREATE TABLE IF NOT EXISTS projection_instances (
    name      VARBINARY(255) NOT NULL,
    owner     VARBINARY(255) NOT NULL,
    version   INT            NOT NULL,
    heartbeat BIGINT         NOT NULL,
    ttl_ms    BIGINT         NOT NULL,
    PRIMARY KEY (name, owner)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;

-- The events skipped under a non-stalling error policy.
CREATE TABLE IF NOT EXISTS projection_dead_letters (
    id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    projection      VARBINARY(255)  NOT NULL,
    segment         INT             NOT NULL,
    global_position BIGINT UNSIGNED NOT NULL,
    stream_id       VARBINARY(512)  NOT NULL DEFAULT '',
    event_type      VARBINARY(255)  NOT NULL,
    error           MEDIUMTEXT      NOT NULL,
    skipped_at      BIGINT          NOT NULL,
    PRIMARY KEY (id),
    KEY projection_dead_letters_segment (projection, segment, global_position),
    KEY projection_dead_letters_stream (projection, stream_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;

-- Requests to apply a stream's dead letters again (Runner.ReplayStream),
-- and per segment holding dead letters of the stream, whether it tried the
-- request and the error it got.
CREATE TABLE IF NOT EXISTS projection_replays (
    id        BIGINT UNSIGNED NOT NULL,
    name      VARBINARY(255)  NOT NULL,
    stream_id VARBINARY(512)  NOT NULL,
    PRIMARY KEY (id),
    KEY projection_replays_stream (name, stream_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;

-- The number of the last replay request, in one row. An AUTO_INCREMENT would
-- start over from the highest row left when MySQL 5.7 restarts.
CREATE TABLE IF NOT EXISTS projection_replay_counter (
    id   TINYINT UNSIGNED NOT NULL,
    last BIGINT UNSIGNED  NOT NULL DEFAULT 0,
    PRIMARY KEY (id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;

INSERT IGNORE INTO projection_replay_counter (id) VALUES (1);

CREATE TABLE IF NOT EXISTS projection_replay_segments (
    replay  BIGINT UNSIGNED NOT NULL,
    segment INT             NOT NULL,
    done    BOOLEAN         NOT NULL DEFAULT FALSE,
    error   MEDIUMTEXT      NULL,
    PRIMARY KEY (replay, segment),
    CONSTRAINT projection_replay_segments_replay
        FOREIGN KEY (replay) REFERENCES projection_replays (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;

-- Automations: one row per segment of each automation (automation.Store).
-- owner and epoch fence the current lease, which runs until lease_until;
-- paused_until holds a Deferred pause, 0 for none. first_seen and
-- last_served order the fair hand-out across group_key and segment_key;
-- last_served is NULL until the segment is first served. A key too long for
-- segment_key is stored there cut off with its hash, and in full in long_key.
CREATE TABLE IF NOT EXISTS automation_segments (
    name         VARBINARY(255)  NOT NULL,
    segment_key  VARBINARY(512)  NOT NULL,
    long_key     LONGBLOB        NULL,
    group_key    LONGBLOB        NOT NULL,
    owner        VARBINARY(255)  NOT NULL DEFAULT '',
    epoch        BIGINT          NOT NULL DEFAULT 0,
    lease_until  BIGINT          NOT NULL DEFAULT 0,
    paused_until BIGINT          NOT NULL DEFAULT 0,
    first_seen   BIGINT          NOT NULL,
    last_served  BIGINT          NULL,
    PRIMARY KEY (name, segment_key)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;

-- Automation-wide pause, set from a dashboard: a paused automation claims
-- nothing on any instance. Acquire locks the automation's row here.
CREATE TABLE IF NOT EXISTS automation_controls (
    name   VARBINARY(255) NOT NULL,
    paused BOOLEAN        NOT NULL DEFAULT FALSE,
    PRIMARY KEY (name)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;

-- What each instance of an automation last published, for a dashboard.
-- A row is live for ttl_ms after its heartbeat.
CREATE TABLE IF NOT EXISTS automation_instances (
    name        VARBINARY(255) NOT NULL,
    owner       VARBINARY(255) NOT NULL,
    phase       INT            NOT NULL,
    waiting_for TEXT           NOT NULL,
    processed   BIGINT         NOT NULL DEFAULT 0,
    failed      BIGINT         NOT NULL DEFAULT 0,
    deferred    BIGINT         NOT NULL DEFAULT 0,
    last_error  MEDIUMTEXT     NOT NULL,
    heartbeat   BIGINT         NOT NULL,
    ttl_ms      BIGINT         NOT NULL,
    PRIMARY KEY (name, owner)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;
