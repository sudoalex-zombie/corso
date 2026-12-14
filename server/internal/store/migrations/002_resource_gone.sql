-- Resources that discovery no longer finds (deleted or departed accounts).
ALTER TABLE resources ADD COLUMN gone INTEGER NOT NULL DEFAULT 0;
