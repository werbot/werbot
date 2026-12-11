// Extension point: the key store kinds a CA rotation may move its next key
// into. The core has none: the rotate dialog offers only the built-in key
// and hides the choice. The Enterprise overlay replaces this file and lists
// the configured key stores of the organization ([] without the grant or on
// an error).
export type KeyStoreOption = { kind: string; label: string };

export async function listKeyStores(): Promise<KeyStoreOption[]> {
	return [];
}
