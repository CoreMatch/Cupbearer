-- T5 任务C 只读取证（严禁 ALTER/DROP/INSERT）：hrpa 库 profile_keys 现状
SELECT '== server ==' AS section;
SELECT VERSION() AS mysql_version, DATABASE() AS cur;

SELECT '== tables ==' AS section;
SELECT TABLE_NAME, TABLE_ROWS, CREATE_TIME, UPDATE_TIME
FROM information_schema.TABLES
WHERE TABLE_SCHEMA='hrpa' ORDER BY TABLE_NAME;

SELECT '== schema_migrations ==' AS section;
SELECT * FROM hrpa.haygg_schema_migrations ORDER BY version;

SELECT '== profile_keys columns ==' AS section;
SELECT ORDINAL_POSITION, COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, COLUMN_DEFAULT
FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA='hrpa' AND TABLE_NAME='haygg_profile_keys' ORDER BY ORDINAL_POSITION;

SELECT '== profile_keys constraints ==' AS section;
SELECT CONSTRAINT_NAME, CONSTRAINT_TYPE, TABLE_NAME
FROM information_schema.TABLE_CONSTRAINTS
WHERE TABLE_SCHEMA='hrpa' AND TABLE_NAME='haygg_profile_keys' ORDER BY CONSTRAINT_NAME;

SELECT '== profile_keys FK detail ==' AS section;
SELECT k.CONSTRAINT_NAME, k.COLUMN_NAME, k.REFERENCED_TABLE_NAME, k.REFERENCED_COLUMN_NAME,
       r.DELETE_RULE, r.UPDATE_RULE
FROM information_schema.KEY_COLUMN_USAGE k
JOIN information_schema.REFERENTIAL_CONSTRAINTS r
  ON r.CONSTRAINT_SCHEMA=k.TABLE_SCHEMA AND r.CONSTRAINT_NAME=k.CONSTRAINT_NAME
WHERE k.TABLE_SCHEMA='hrpa' AND k.TABLE_NAME='haygg_profile_keys';

SELECT '== profile_keys indexes ==' AS section;
SELECT INDEX_NAME, SEQ_IN_INDEX, COLUMN_NAME, NON_UNIQUE
FROM information_schema.STATISTICS
WHERE TABLE_SCHEMA='hrpa' AND TABLE_NAME='haygg_profile_keys' ORDER BY INDEX_NAME, SEQ_IN_INDEX;

SELECT '== profiles / accounts identity columns ==' AS section;
SELECT TABLE_NAME, COLUMN_NAME, COLUMN_TYPE
FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA='hrpa'
  AND ((TABLE_NAME='haygg_profiles' AND COLUMN_NAME IN ('mojang_uuid','mbe','skin_sync','skin_sync_mark','is_default','account_id'))
    OR (TABLE_NAME='haygg_accounts' AND COLUMN_NAME IN ('mojang_uuid','mbe','skin_sync','skin_sync_mark')))
ORDER BY TABLE_NAME, COLUMN_NAME;

SELECT '== all FK names referencing accounts ==' AS section;
SELECT k.TABLE_NAME, k.CONSTRAINT_NAME, k.COLUMN_NAME, k.REFERENCED_TABLE_NAME
FROM information_schema.KEY_COLUMN_USAGE k
WHERE k.TABLE_SCHEMA='hrpa' AND k.REFERENCED_TABLE_NAME='haygg_accounts' ORDER BY k.TABLE_NAME;

SELECT '== row counts (read only) ==' AS section;
SELECT (SELECT COUNT(*) FROM hrpa.haygg_profile_keys) AS profile_keys_rows,
       (SELECT COUNT(*) FROM hrpa.haygg_profiles) AS profiles_rows,
       (SELECT COUNT(*) FROM hrpa.haygg_accounts) AS accounts_rows;
