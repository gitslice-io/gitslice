-- Support pausing Git mirrors without deleting their configuration and
-- dismissing active mirror alerts per failure category.

ALTER TABLE slice_git_mirrors ADD COLUMN paused TINYINT(1) NOT NULL DEFAULT 0;
ALTER TABLE slice_git_mirrors ADD COLUMN alert_dismissed_reason VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE slice_git_mirrors ADD COLUMN alert_dismissed_at DATETIME(6) NULL;
