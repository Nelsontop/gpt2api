-- +goose Up
-- +goose StatementBegin
-- 幂等：已存在 consecutive_test_failures 时跳过。
SET @__klein_stmt := (
  SELECT IF(
    (SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS
      WHERE TABLE_SCHEMA = DATABASE()
        AND TABLE_NAME = 'account'
        AND COLUMN_NAME = 'consecutive_test_failures') < 1,
    'ALTER TABLE `account` ADD COLUMN `consecutive_test_failures` INT NOT NULL DEFAULT 0 COMMENT ''连续连通测试失败次数'' AFTER `last_test_status`',
    'SELECT 1'
  )
);
PREPARE __klein_prep FROM @__klein_stmt;
EXECUTE __klein_prep;
DEALLOCATE PREPARE __klein_prep;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
SET @__klein_stmt := (
  SELECT IF(
    (SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS
      WHERE TABLE_SCHEMA = DATABASE()
        AND TABLE_NAME = 'account'
        AND COLUMN_NAME = 'consecutive_test_failures') > 0,
    'ALTER TABLE `account` DROP COLUMN `consecutive_test_failures`',
    'SELECT 1'
  )
);
PREPARE __klein_prep FROM @__klein_stmt;
EXECUTE __klein_prep;
DEALLOCATE PREPARE __klein_prep;
-- +goose StatementEnd
