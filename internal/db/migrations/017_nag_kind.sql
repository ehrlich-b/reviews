-- What a nag_plan row's DM is: '' the daily DM (the only kind before NAG_CADENCE), 'queue' the DM sent when a PR
-- lands in someone's queue, 'digest' the morning digest of what's still waiting. A queue DM and that day's digest
-- may both list the same PR, so the kind is part of the dedup key. So is the mode: a queue row planned in shadow
-- must not swallow the live row for the same PR later that day, or the live send is never recorded and repeats.
ALTER TABLE nag_plan ADD COLUMN kind TEXT NOT NULL DEFAULT '';
DROP INDEX nag_plan_dedup;
CREATE UNIQUE INDEX nag_plan_dedup ON nag_plan(day, recipient, repo, number, suppressed_by, kind, mode);
