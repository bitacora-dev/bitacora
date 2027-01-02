import type { Host } from "./api";

// The fields a host label is built from.
export type LabelledHost = Pick<Host, "id" | "name" | "hostname">;

// shortHostID is the last six characters of a host id. For the ULID-style
// ids the hub mints today that is part of the random component; an older
// id can end in a predictable suffix, which still tells two hosts apart
// but says nothing about which one is genuine.
export function shortHostID(id: string): string {
  return id.slice(-6);
}

// hostLabel names a host everywhere the panel shows one:
//   - the operator's name wins and is shown alone;
//   - otherwise the hostname from the agent's own manifest, with the short
//     id beside it: any agent can choose its hostname and two agents can
//     send the same one;
//   - a name or hostname that is blank after trimming counts as absent, so
//     a host whose blank hostname was stored before the hub refused it is
//     labelled by its id.
// The result is plain text; callers render it as text, never as markup.
export function hostLabel(host: LabelledHost): string {
  const name = host.name?.trim();
  if (name) return name;
  const hostname = host.hostname?.trim();
  if (hostname) return `${hostname} · ${shortHostID(host.id)}`;
  return host.id;
}
