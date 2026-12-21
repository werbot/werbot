import { expect, test } from 'vitest';
import { eventDetails } from './details.js';

test('event details read in key order, whatever the wire order', () => {
	expect(eventDetails({ org_id: 'o-1', name: 'Globex' })).toBe('name: Globex · org_id: o-1');
	expect(eventDetails({ name: 'Globex', org_id: 'o-1' })).toBe('name: Globex · org_id: o-1');
	expect(eventDetails({ limits: { seats: 5 } })).toBe('limits: {"seats":5}');
	expect(eventDetails(undefined)).toBe('');
});
