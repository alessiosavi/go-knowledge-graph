CREATE TABLE conversations (
    id TEXT NOT NULL PRIMARY KEY,
    caller_source TEXT NOT NULL,
    caller_name TEXT NOT NULL,
    domain TEXT NOT NULL,
    user_key TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    last_used_at INTEGER NOT NULL,
    revision INTEGER NOT NULL
);
CREATE INDEX conversations_by_use ON conversations (last_used_at, id);
CREATE INDEX conversations_by_user ON conversations (user_key, caller_source, caller_name);

CREATE TABLE responses (
    id TEXT NOT NULL PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    previous_id TEXT NOT NULL,
    metadata BLOB NOT NULL,
    rendered BLOB,
    turn BLOB NOT NULL,
    authorization_scope BLOB NOT NULL,
    checkpoint BLOB
);
CREATE INDEX responses_by_conversation ON responses (conversation_id);

CREATE TABLE conversation_deletions (
    id TEXT NOT NULL PRIMARY KEY,
    expires_at INTEGER NOT NULL
);
CREATE INDEX conversation_deletions_by_expiry ON conversation_deletions (expires_at);

CREATE TABLE response_deletions (
    id TEXT NOT NULL PRIMARY KEY,
    caller_source TEXT NOT NULL,
    caller_name TEXT NOT NULL,
    domain TEXT NOT NULL,
    expires_at INTEGER NOT NULL
);
CREATE INDEX response_deletions_by_expiry ON response_deletions (expires_at);

CREATE TABLE forget_fences (
    caller_source TEXT NOT NULL,
    caller_name TEXT NOT NULL,
    user_key TEXT NOT NULL,
    matched INTEGER NOT NULL,
    forgotten_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    PRIMARY KEY (caller_source, caller_name, user_key, matched)
);
CREATE INDEX forget_fences_by_expiry ON forget_fences (expires_at);

-- Distinguish cache keys even when an expired or evicted ID is reused.
CREATE TABLE revision_counter (revision INTEGER NOT NULL);
INSERT INTO revision_counter VALUES (0);
