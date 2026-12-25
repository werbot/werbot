// What the request form holds, and what it sends.
import { durationFromMs } from '@bufbuild/protobuf/wkt';
import type { MessageInitShape } from '@bufbuild/protobuf';
import { formatDuration } from '#lib/duration.js';
import type { RequestAccessRequestSchema, SupportAccessRequest } from '#lib/gen/werbot/v1/support_access_pb.js';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';

// minutes; an emergency access lasts an hour at most
const EMERGENCY_MAX = 60;
const MINUTES = [15, 30, 60, 120, 240];
/** The shortest reason that the server takes, in characters as it counts them. */
const REASON_MIN = 10;

export class RequestDraft {
	orgId = $state('');
	reason = $state('');
	ticket = $state('');
	role = $state(String(Role.MEMBER));
	duration = $state('60');
	emergency = $state(false);
	/** a reason was to be sent that is too short */
	short = $state(false);

	get durations() {
		return MINUTES.filter((n) => !this.emergency || n <= EMERGENCY_MAX).map((n) => ({ value: String(n), label: formatDuration(durationFromMs(n * 60_000)) }));
	}

	/** Each time the form opens and when another organization is chosen: an emergency is never carried over. */
	calm = () => {
		this.emergency = false;
		this.short = false;
	};

	/** After the emergency box: the duration must be one that the list still has. */
	cap = () => {
		if (this.emergency && Number(this.duration) > EMERGENCY_MAX) this.duration = String(EMERGENCY_MAX);
	};

	/** Sends what the form holds; after the server made the request the form is empty again. */
	submit = async (send: (req: MessageInitShape<typeof RequestAccessRequestSchema>) => Promise<SupportAccessRequest | undefined>) => {
		const reason = this.reason.trim();
		// code points, not the UTF-16 units that minlength counts: five emoji are not ten characters
		this.short = [...reason].length < REASON_MIN;
		if (this.short) return;
		const made = await send({
			orgId: this.orgId,
			reason,
			ticket: this.ticket.trim(),
			role: Number(this.role),
			duration: durationFromMs(Number(this.duration) * 60_000),
			emergency: this.emergency
		});
		if (made) {
			this.orgId = this.reason = this.ticket = '';
			this.calm();
		}
		return made;
	};
}
