import { expect, test } from 'vitest';
import { eventData, eventDetails, eventMSP } from './details.js';

test('event details read in key order, whatever the wire order', () => {
	expect(eventDetails({ org_id: 'o-1', name: 'Globex' })).toBe('name: Globex · org_id: o-1');
	expect(eventDetails({ name: 'Globex', org_id: 'o-1' })).toBe('name: Globex · org_id: o-1');
	expect(eventDetails({ limits: { seats: 5 } })).toBe('limits: {"seats":5}');
	expect(eventDetails(undefined)).toBe('');
});

test('an empty text of an event of somebody else says that it is hidden from support', () => {
	const hidden = JSON.parse(eventData({ command: '', steps: [{ text: '' }], target: '', note: '', text_hidden: true }));
	expect(hidden).toEqual({ command: 'Hidden from support', steps: [{ text: 'Hidden from support' }], target: 'Hidden from support', note: '', text_hidden: true });
	// without the mark an empty text was empty from the start
	expect(JSON.parse(eventData({ command: '' }))).toEqual({ command: '' });
	expect(eventData(undefined)).toBe('{}');
});

test('an event about an MSP names it, and no other event does', () => {
	expect(eventMSP({ mode: 'standing', msp_parent_org_name: 'Northwind' })).toBe('Northwind');
	expect([eventMSP(), eventMSP({ requester_name: 'Ann (ann)' }), eventMSP({ msp_parent_org_name: 1 })]).toEqual(['', '', '']);
});
