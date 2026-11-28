-- Test-only accounts of the databases stand's MariaDB 11 (password
-- "werbot-stand-pw" for each), used by the mysqlconnector integration
-- tests. The entrypoint creates the database app (MARIADB_DATABASE) first.
CREATE TABLE app.t (id INT PRIMARY KEY, note VARCHAR(64) NOT NULL);
INSERT INTO app.t VALUES (1, 'a'), (2, 'b'), (3, 'c');

-- the resource account: everything on app, mysql_native_password
CREATE USER 'werbot'@'%' IDENTIFIED BY 'werbot-stand-pw';
GRANT ALL ON app.* TO 'werbot'@'%';
-- agent_readonly accounts: only reads, a write, a write through a default role
CREATE USER 'werbot_ro'@'%' IDENTIFIED BY 'werbot-stand-pw';
GRANT SELECT, SHOW VIEW ON app.* TO 'werbot_ro'@'%';
CREATE USER 'werbot_rw'@'%' IDENTIFIED BY 'werbot-stand-pw';
GRANT SELECT, INSERT ON app.* TO 'werbot_rw'@'%';
CREATE ROLE werbot_writer;
GRANT INSERT ON app.* TO werbot_writer;
CREATE USER 'werbot_role'@'%' IDENTIFIED BY 'werbot-stand-pw';
GRANT SELECT ON app.* TO 'werbot_role'@'%';
GRANT werbot_writer TO 'werbot_role'@'%';
SET DEFAULT ROLE werbot_writer FOR 'werbot_role'@'%';
-- reads only, with a chain of authentication plugins: its SHOW GRANTS line
-- ends in IDENTIFIED VIA … USING …
CREATE USER 'werbot_via'@'%' IDENTIFIED VIA mysql_native_password USING PASSWORD('werbot-stand-pw') OR unix_socket;
GRANT SELECT ON app.* TO 'werbot_via'@'%';
-- logs in only with the stand's client certificate (gencerts.sh)
CREATE USER 'werbot_x509'@'%' REQUIRE X509;
GRANT SELECT ON app.* TO 'werbot_x509'@'%';
