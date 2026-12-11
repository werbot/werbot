// Extension point: the form fields and the labels of module audit sink
// kinds, by kind. The core has none: a module kind without fields gets a
// JSON config textarea, one without a label its kind name. The Enterprise
// overlay replaces this file (data only; the field type and buildConfigJSON
// are in #lib/auditsinks/fields).
import type { AuditSinkField } from '#lib/auditsinks/fields.js';

export const auditSinkFields: Record<string, AuditSinkField[]> = {};

export const auditSinkKindLabels: Record<string, () => string> = {};
