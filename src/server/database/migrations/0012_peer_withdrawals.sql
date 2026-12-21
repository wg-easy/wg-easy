CREATE TABLE `peer_withdrawals_table` (
	`client_id` integer NOT NULL,
	`public_key` text NOT NULL,
	PRIMARY KEY(`client_id`, `public_key`)
);
