-- Being on a team is what lets a person in, and until now deleting a team could leave its members behind.
DELETE FROM team_memberships WHERE team_name NOT IN (SELECT name FROM teams);

-- An older binary still forgets them when it deletes a team, and this migration doesn't run again when a newer one is back.
-- The database remembers for it.
CREATE TRIGGER teams_delete_members AFTER DELETE ON teams BEGIN
    DELETE FROM team_memberships WHERE team_name = OLD.name;
END;
