// Egress guard for public-cloud deployments. Monitoring jobs contain
// user-supplied URLs; on a cloud node the instance metadata service
// (169.254.169.254, metadata.google.internal, the EKS Pod Identity agent at
// 169.254.170.23, ...) would hand out the node's or pod's cloud credentials to
// anyone who can create a job. The guard refuses link-local and metadata
// destinations at DNS-resolution time, so a hostname that resolves (or
// re-resolves) to such an address is blocked too.
//
// On by default; SYNMON_BLOCK_METADATA=false turns it off (e.g. to monitor
// a metadata endpoint on purpose). Kubernetes NetworkPolicy egress rules in
// the cloud packages enforce the same at the network layer, which also
// covers the Playwright browser.
import dns from 'node:dns';
import net from 'node:net';

const METADATA_HOSTS = new Set([
  'metadata.google.internal', 'metadata.goog', 'metadata', 'instance-data', 'instance-data.ec2.internal',
]);

export const guardEnabled = () => (process.env.SYNMON_BLOCK_METADATA ?? 'true') !== 'false';

function v4ToInt(ip) {
  return ip.split('.').reduce((a, o) => (a << 8) + Number(o), 0) >>> 0;
}

/** True for link-local / cloud metadata addresses (IPv4, IPv6, IPv4-mapped). */
export function isBlockedAddress(ip) {
  let a = ip.toLowerCase();
  if (a.startsWith('::ffff:') && net.isIPv4(a.slice(7))) a = a.slice(7);
  if (net.isIPv4(a)) {
    const n = v4ToInt(a);
    if ((n & 0xffff0000) >>> 0 === v4ToInt('169.254.0.0')) return true; // link-local: AWS/GCP/Azure/OCI metadata, EKS pod identity
    if (n === v4ToInt('100.100.100.200')) return true; // Alibaba Cloud metadata
    return false;
  }
  if (net.isIPv6(a)) {
    if (a === 'fd00:ec2::254' || a === 'fd00:ec2::23') return true; // AWS IMDS / Pod Identity over IPv6
    if (/^fe[89ab][0-9a-f]?:/.test(a)) return true; // fe80::/10 link-local
  }
  return false;
}

export function blockedError(host, addr) {
  const e = new Error(`egress to ${host}${addr && addr !== host ? ` (${addr})` : ''} is blocked: link-local / cloud metadata address (set SYNMON_BLOCK_METADATA=false to allow)`);
  e.code = 'EGRESS_BLOCKED';
  return e;
}

/** Throws for URLs whose host is a metadata name or a blocked IP literal. */
export function checkUrl(urlStr) {
  if (!guardEnabled()) return;
  const u = new URL(urlStr);
  const host = u.hostname.replace(/^\[|\]$/g, '').toLowerCase().replace(/\.$/, '');
  if (METADATA_HOSTS.has(host)) throw blockedError(host);
  if (net.isIP(host) && isBlockedAddress(host)) throw blockedError(host);
}

/** dns.lookup replacement for http(s).request that refuses blocked results. */
export function guardedLookup(hostname, options, callback) {
  if (typeof options === 'function') { callback = options; options = {}; }
  if (METADATA_HOSTS.has(String(hostname).toLowerCase().replace(/\.$/, ''))) {
    process.nextTick(() => callback(blockedError(hostname)));
    return;
  }
  dns.lookup(hostname, { ...options, all: true }, (err, addrs) => {
    if (err) return callback(err);
    const bad = addrs.find((x) => isBlockedAddress(x.address));
    if (bad) return callback(blockedError(hostname, bad.address));
    if (options.all) return callback(null, addrs);
    return callback(null, addrs[0].address, addrs[0].family);
  });
}
