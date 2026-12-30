-- Name of the account on its Git server: tells which one owns a repository.
ALTER TABLE git_accounts ADD COLUMN login TEXT NOT NULL DEFAULT '';
