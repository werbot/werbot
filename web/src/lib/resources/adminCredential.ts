import type { GetFeaturesResponse } from '#lib/gen/werbot/v1/system_pb.js';
import { visible } from '#lib/features.js';

/** The credential slot Enterprise modules manage a resource with. */
export const ADMIN_SLOT = 'admin';

/** The login name the server accepts in the admin slot (an HTML pattern). */
export const ADMIN_USERNAME_PATTERN = '[A-Za-z0-9_][A-Za-z0-9_.@$\\-]{0,127}';

/** The admin block shows for a type taking a password when the license has dynamic database users or rotation. */
export const adminShown = (f: Pick<GetFeaturesResponse, 'features'>, kinds: readonly string[]): boolean =>
	kinds.includes('password') && visible({ feature: ['dynamic_db_users', 'rotation'] }, f, '');
