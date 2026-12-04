-- "I can't review this" may say why: plain text, up to 500 characters, shown on /nag and to whoever
-- the batch moves to, never in a Slack DM. Empty for every other kind and for a decline without one.
ALTER TABLE nag_optouts ADD COLUMN reason TEXT NOT NULL DEFAULT '';
