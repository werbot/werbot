// Extension point: the forms of secret store kinds other than vault, by
// kind. The core has none: the store form offers only Vault. A kind shows
// when the server lists it (ListSecretStoreKinds), it has a form here and
// its feature is licensed. The Enterprise overlay replaces this file (data
// only; the types are in #lib/secretstores/fields).
import type { StoreKindForm } from '#lib/secretstores/fields.js';

export const storeKinds: StoreKindForm[] = [];
