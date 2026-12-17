ALTER TABLE `general_table` ADD `user_delete_policy` text DEFAULT 'block' NOT NULL;--> statement-breakpoint
ALTER TABLE `users_table` ADD `session_version` integer DEFAULT 0 NOT NULL;