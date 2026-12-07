// Extension point: the form fields of module audit sink kinds, by kind. The
// core has none: a module kind without fields gets a JSON config textarea.
// The Enterprise overlay replaces this file (data only; the field type and
// buildConfigJSON are in #lib/auditsinks/fields).
import type { AuditSinkField } from '#lib/auditsinks/fields.js';

export const auditSinkFields: Record<string, AuditSinkField[]> = {};
