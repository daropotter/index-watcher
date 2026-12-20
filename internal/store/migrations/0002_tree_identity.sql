-- Mount identity, second part (DESIGN §6.4): the mounted directory of the
-- filesystem (mountinfo "root" field) and, for filesystems on block
-- devices, the filesystem id (statfs f_fsid). NULL for identities recorded
-- before this migration: such fields are not compared and are filled in the
-- next time the tree is verified online.

ALTER TABLE trees ADD COLUMN mount_root TEXT;
ALTER TABLE trees ADD COLUMN fs_id      TEXT;
