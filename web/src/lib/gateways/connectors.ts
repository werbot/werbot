// Capabilities a gateway reports among its connectors; they are not resource types.
const capabilities = new Set(['ssh-hostcert', 'ssh-relay', 'session-recheck']);

/** The resource types among a gateway's reported connectors. */
export const connectorTypes = (connectors: string[]): string[] => connectors.filter((c) => !capabilities.has(c));
