-- AI Group Practice Room schema (PostgreSQL dialect)
-- Embedded by db/postgres.go and executed inside InitDB() so that
-- existing production databases gain these tables at startup,
-- just as they do for masterclasses, notifications, and buddy connections.
--
-- The group's state machine (answering → teach_back → completed) is driven
-- by the `current_round.phase` column; a new practice session begins when
-- the host calls POST /start, which atomically transitions a new round into
-- the `answering` phase. Members submit blind initial thoughts during
-- `answering`; the API masks peer responses until the phase is revealed.
--
-- A `round_id` + `user_id` + `phase` triple is unique: a user gets exactly
-- one trial per phase per round (1-trial teach-back invariant).

CREATE TABLE IF NOT EXISTS practice_groups (
    id BIGSERIAL PRIMARY KEY,
    host_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    title VARCHAR(100) NOT NULL CHECK (char_length(title) BETWEEN 3 AND 100),
    invite_code VARCHAR(8) NOT NULL UNIQUE,
    min_members INT NOT NULL DEFAULT 2 CHECK (min_members BETWEEN 2 AND 5),
    max_members INT NOT NULL DEFAULT 5 CHECK (max_members BETWEEN 2 AND 5),
    domain_mode VARCHAR(20) NOT NULL DEFAULT 'cycle' CHECK (domain_mode IN ('cycle', 'random')),
    answer_seconds INT NOT NULL DEFAULT 120 CHECK (answer_seconds BETWEEN 60 AND 300),
    teachback_seconds INT NOT NULL DEFAULT 90 CHECK (teachback_seconds BETWEEN 60 AND 300),
    current_domain VARCHAR(30),
    status VARCHAR(20) NOT NULL DEFAULT 'idle' CHECK (status IN ('idle', 'active', 'completed')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (min_members <= max_members)
);
CREATE INDEX IF NOT EXISTS idx_practice_groups_host ON practice_groups(host_id, status);
CREATE INDEX IF NOT EXISTS idx_practice_groups_code ON practice_groups(invite_code);

CREATE TABLE IF NOT EXISTS practice_group_members (
    group_id BIGINT NOT NULL REFERENCES practice_groups(id) ON DELETE CASCADE,
    user_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role VARCHAR(10) NOT NULL DEFAULT 'member' CHECK (role IN ('host', 'member')),
    joined_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (group_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_practice_members_user ON practice_group_members(user_id, group_id);

-- A round is one question+teachback exchange within a session.
-- `phase` is the state-machine column: 'answering' → 'teach_back' → 'completed'.
-- `started_at` / `deadline_at` drive the countdown timer; when the deadline
-- expires, the API auto-advances the phase.
CREATE TABLE IF NOT EXISTS practice_rounds (
    id BIGSERIAL PRIMARY KEY,
    group_id BIGINT NOT NULL REFERENCES practice_groups(id) ON DELETE CASCADE,
    domain VARCHAR(30) NOT NULL,
    question TEXT NOT NULL,
    phase VARCHAR(16) NOT NULL DEFAULT 'answering' CHECK (phase IN ('answering', 'teach_back', 'completed')),
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deadline_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_practice_rounds_group ON practice_rounds(group_id, id);

-- One row per member-phase round. UNIQUE(group_id, user_id, phase) enforces
-- the 1-trial invariant at the database level; the API translates a
-- duplicate-key error into HTTP 409 Conflict.
CREATE TABLE IF NOT EXISTS practice_submissions (
    id BIGSERIAL PRIMARY KEY,
    round_id BIGINT NOT NULL REFERENCES practice_rounds(id) ON DELETE CASCADE,
    user_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    phase VARCHAR(16) NOT NULL CHECK (phase IN ('initial', 'teach_back')),
    response_text TEXT NOT NULL,
    verdict VARCHAR(16),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (round_id, user_id, phase)
);
CREATE INDEX IF NOT EXISTS idx_practice_submissions_round ON practice_submissions(round_id, phase);

ALTER TABLE practice_groups ENABLE ROW LEVEL SECURITY;
ALTER TABLE practice_group_members ENABLE ROW LEVEL SECURITY;
ALTER TABLE practice_rounds ENABLE ROW LEVEL SECURITY;
ALTER TABLE practice_submissions ENABLE ROW LEVEL SECURITY;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname='anon') THEN
        REVOKE ALL ON practice_groups, practice_group_members, practice_rounds, practice_submissions FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname='authenticated') THEN
        REVOKE ALL ON practice_groups, practice_group_members, practice_rounds, practice_submissions FROM authenticated;
    END IF;
END $$;
