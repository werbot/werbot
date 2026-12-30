import { Role } from '#lib/gen/werbot/v1/user_pb.js';

/** Who sets up applications, cloud consoles and the apps domain: owners and admins, never support, whose role is admin too. */
export const managesApps = (role: Role | undefined, support: boolean): boolean => !support && (role === Role.OWNER || role === Role.ADMIN);
