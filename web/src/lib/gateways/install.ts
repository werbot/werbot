const community = 'ghcr.io/werbot/werbot';
const enterprise = 'ghcr.io/werbot/werbot-ee';

const release = (version: string) => /^\d+\.\d+\.\d+$/.test(version);
// x.y.z and x.y.z-rc.n are published as images v<version> in both editions, charts only for x.y.z;
// any other version (dev, snapshots, none) has neither, and only the Community image has `latest`
const tag = (version: string) => (release(version) || /^\d+\.\d+\.\d+-rc\.\d+$/.test(version) ? `v${version}` : undefined);

// the rule of check_server in deploy/install.sh: over plain http only from this machine
const installable = /^(https:\/\/.|http:\/\/(localhost|\[::1\]|127\.[\d.]*)(:\d*)?(\/|$))/;

/** The Linux command; hostToken also registers the machine as an SSH host of the pool. undefined: install.sh refuses this server address. */
export const installCommand = (webURL: string, token: string, hostToken?: string): string | undefined =>
	installable.test(webURL) ? `curl -fsSL ${webURL}/install.sh | sudo sh -s -- --token ${token}${hostToken ? ` --with-host ${hostToken}` : ''}` : undefined;

/** undefined: no public image fits the version (Enterprise development build). */
export function dockerCommand(webURL: string, token: string, version: string, edition?: string): string | undefined {
	const ee = edition === 'enterprise';
	const t = tag(version) ?? (ee ? undefined : 'latest');
	return t && `docker run -d --name werbot-gateway --restart unless-stopped -v werbot-gateway:/var/lib/werbot -e WERBOT_GATEWAY_SERVER_URL=${webURL} -e WERBOT_GATEWAY_JOIN_TOKEN=${token} ${ee ? enterprise : community}:${t} gateway`;
}

/** Community x.y.z pins the chart; a candidate or Enterprise pins the image only, as Enterprise patch releases have no chart. undefined: as for Docker. */
export function helmCommand(webURL: string, token: string, version: string, edition?: string): string | undefined {
	const ee = edition === 'enterprise';
	const t = tag(version);
	if (ee && !t) return undefined;
	const chart = release(version) && !ee ? ` --version ${version}` : '';
	const repository = ee ? ` --set image.repository=${enterprise}` : '';
	const image = t && (ee || !release(version)) ? ` --set image.tag=${t}` : '';
	return `helm install werbot-gateway oci://ghcr.io/werbot/charts/werbot-gateway${chart} --set serverURL=${webURL} --set joinToken=${token}${repository}${image}`;
}
