// Test-only MongoDB accounts of the databases stand; the image's entrypoint
// runs this once, as root, while its temporary server is up.
const admin = db.getSiblingDB("admin");
admin.createUser({ user: "app", pwd: "werbot-stand-pw", roles: [{ role: "root", db: "admin" }] });
admin.createUser({ user: "agent", pwd: "werbot-stand-pw", roles: [{ role: "readAnyDatabase", db: "admin" }] });
