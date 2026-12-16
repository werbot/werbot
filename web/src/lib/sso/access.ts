import { Role } from '#lib/gen/werbot/v1/user_pb.js';

/** Only an owner changes identity providers: through one an admin could sign in as an owner. An admin reads them. */
export const canChangeIdentityProviders = (role: Role | undefined): boolean => role === Role.OWNER;
