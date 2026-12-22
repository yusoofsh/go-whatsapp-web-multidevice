package chatstorage

import "database/sql"

// Named fork migration, independent of upstream numbered migrations. The
// complete table rebuild and ledger entry share one transaction.
const reactionScopeMigration = `
CREATE TABLE message_reactions_scoped (
 message_id VARCHAR(255) NOT NULL,
 chat_jid VARCHAR(255) NOT NULL,
 device_id VARCHAR(255) NOT NULL DEFAULT '',
 reactor_jid VARCHAR(255) NOT NULL,
 emoji TEXT NOT NULL DEFAULT '',
 is_from_me BOOLEAN DEFAULT FALSE,
 reaction_timestamp TIMESTAMP NOT NULL,
 created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
 updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
 PRIMARY KEY(message_id,chat_jid,reactor_jid,device_id)
);
INSERT INTO message_reactions_scoped
 (message_id,chat_jid,device_id,reactor_jid,emoji,is_from_me,reaction_timestamp,created_at,updated_at)
 SELECT message_id,chat_jid,device_id,reactor_jid,emoji,is_from_me,reaction_timestamp,created_at,updated_at FROM message_reactions;
DROP TABLE message_reactions;
ALTER TABLE message_reactions_scoped RENAME TO message_reactions;
CREATE INDEX idx_message_reactions_lookup ON message_reactions(device_id,chat_jid,message_id);
`

// postgresReactionScopeMigration gives PostgreSQL the same reaction identity.
const postgresReactionScopeMigration = `
ALTER TABLE message_reactions DROP CONSTRAINT message_reactions_pkey;
ALTER TABLE message_reactions ADD PRIMARY KEY (message_id, chat_jid, reactor_jid, device_id);
`

const reactionScopeMigrationID = "20260925_reaction_chat_identity"

// applyForkMigrations does not modify schema_info, whose versions belong upstream.
func (r *SQLRepository) applyForkMigrations() error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	migration := reactionScopeMigration
	if r.postgres {
		migration = postgresReactionScopeMigration
		// CREATE TABLE IF NOT EXISTS alone can race between two first boots.
		if _, err = tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('gowa:fork-migrations:' || current_schema(), 0))"); err != nil {
			return err
		}
	}
	if _, err = tx.Exec("CREATE TABLE IF NOT EXISTS gowa_fork_schema_info (migration_id TEXT PRIMARY KEY, applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP)"); err != nil {
		return err
	}
	var applied string
	err = tx.QueryRow(r.bind("SELECT migration_id FROM gowa_fork_schema_info WHERE migration_id=?").text, reactionScopeMigrationID).Scan(&applied)
	if err == nil {
		return tx.Commit()
	}
	if err != sql.ErrNoRows {
		return err
	}
	if _, err = tx.Exec(migration); err != nil {
		return err
	}
	if _, err = tx.Exec(r.bind("INSERT INTO gowa_fork_schema_info(migration_id) VALUES(?)").text, reactionScopeMigrationID); err != nil {
		return err
	}
	return tx.Commit()
}
