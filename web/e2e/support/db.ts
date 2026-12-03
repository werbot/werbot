// dbURL is the e2e stand's database: the server and the fixtures that seed it use the same one.
export const dbURL = process.env.WERBOT_E2E_DATABASE_URL ?? 'postgres://postgres:password@localhost:27432/werbot_e2e?sslmode=disable';
