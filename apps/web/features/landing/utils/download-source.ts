import type { DownloadAssets, DownloadKey, DownloadSizes } from "./parse-release-assets";

/**
 * Self-hosted download feed.
 *
 * The upstream landing page reads GitHub Releases (`github-release.ts`). This
 * deployment serves its own artifacts (desktop installers + CLI) from the
 * internal downloads mirror and publishes the same `manifest.json` the
 * desktop/mobile updaters consume, so the download page reads that manifest
 * instead of GitHub.
 *
 * `MULTICA_DOWNLOAD_MANIFEST_URL` overrides the manifest location;
 * `MULTICA_DOWNLOAD_BASE_URL` overrides only the base used to resolve
 * relative artifact paths. Both are read at request time (server components).
 */
export const DEFAULT_DOWNLOAD_BASE_URL = "http://192.168.28.177:30890/downloads";

/** Browseable index of every published artifact (the "all releases" link). */
export const SELF_HOSTED_DOWNLOAD_DIR_URL = `${DEFAULT_DOWNLOAD_BASE_URL}/`;

export function getDownloadBaseUrl(): string {
  const fromEnv = process.env.MULTICA_DOWNLOAD_BASE_URL?.trim();
  return (fromEnv || DEFAULT_DOWNLOAD_BASE_URL).replace(/\/+$/, "");
}

export function getDownloadManifestUrl(): string {
  const fromEnv = process.env.MULTICA_DOWNLOAD_MANIFEST_URL?.trim();
  if (fromEnv) return fromEnv;
  return `${getDownloadBaseUrl()}/manifest.json`;
}

export interface SelfHostedDesktopArtifact {
  version?: string;
  os?: string;
  arch?: string;
  file?: string;
  size?: number;
}

export interface SelfHostedMobileArtifact {
  version?: string;
  os?: string;
  arch?: string;
  file?: string;
  sha256?: string;
  size?: number;
}

export interface SelfHostedManifest {
  updated_at?: string;
  source?: { base_url?: string };
  desktop?: {
    latest?: string;
    artifacts?: SelfHostedDesktopArtifact[];
  };
  mobile?: {
    latest?: string | null;
    artifacts?: SelfHostedMobileArtifact[];
  };
}

/** One downloadable Android build (an APK for a single ABI). */
export interface MobileDownloadArtifact {
  arch: string;
  url: string;
  size?: number;
  sha256?: string;
}

export interface MobileRelease {
  version: string | null;
  artifacts: MobileDownloadArtifact[];
}

export interface SelfHostedRelease {
  version: string | null;
  publishedAt: string | null;
  htmlUrl: string | null;
  assets: DownloadAssets;
  sizes: DownloadSizes;
  mobile?: MobileRelease;
}

/** Resolve an artifact path (relative to the feed) to an absolute download URL. */
export function resolveArtifactUrl(file: string, baseUrl: string): string {
  if (/^https?:\/\//i.test(file)) return file;
  return new URL(file.replace(/^\/+/, ""), `${baseUrl.replace(/\/+$/, "")}/`).href;
}

/** Map an artifact's os/arch/extension to the download-page asset key. */
function assetKeyFor(os: string, arch: string, ext: string): DownloadKey | undefined {
  const o = os.toLowerCase();
  const a = arch.toLowerCase();
  const e = ext.toLowerCase();

  if (o === "windows") {
    if (e !== "exe") return undefined;
    if (a === "x64" || a === "amd64" || a === "x86_64") return "winX64Exe";
    if (a === "arm64" || a === "aarch64") return "winArm64Exe";
    return undefined;
  }

  if (o === "mac" || o === "macos" || o === "darwin") {
    const archKey = a === "arm64" || a === "aarch64" ? "macArm64" : a === "x64" || a === "amd64" ? "macX64" : null;
    if (!archKey) return undefined;
    if (e === "dmg") return `${archKey}Dmg` as DownloadKey;
    if (e === "zip") return `${archKey}Zip` as DownloadKey;
    return undefined;
  }

  if (o === "linux") {
    const archKey =
      a === "amd64" || a === "x86_64" || a === "x64"
        ? "linuxAmd64"
        : a === "arm64" || a === "aarch64"
          ? "linuxArm64"
          : null;
    if (!archKey) return undefined;
    if (e === "appimage") return `${archKey}AppImage` as DownloadKey;
    if (e === "deb") return `${archKey}Deb` as DownloadKey;
    if (e === "rpm") return `${archKey}Rpm` as DownloadKey;
    return undefined;
  }

  return undefined;
}

/**
 * Turn the self-hosted `manifest.json` into the shape the download page
 * renders (`LatestRelease`). Returns null when the manifest carries no
 * desktop section so callers can fall back.
 */
export function parseSelfHostedRelease(
  manifest: unknown,
  manifestUrl: string = getDownloadManifestUrl(),
): SelfHostedRelease | null {
  if (!manifest || typeof manifest !== "object" || Array.isArray(manifest)) return null;
  const m = manifest as SelfHostedManifest;
  const desktop = m.desktop;
  if (!desktop || typeof desktop !== "object") return null;

  const artifacts = Array.isArray(desktop.artifacts) ? desktop.artifacts : [];
  const sourceBase =
    typeof m.source?.base_url === "string" && m.source.base_url.trim()
      ? m.source.base_url.trim()
      : manifestUrl.replace(/\/[^/]*$/, "");
  const baseUrl = sourceBase.replace(/\/+$/, "");

  const assets: DownloadAssets = {};
  const sizes: DownloadSizes = {};
  for (const artifact of artifacts) {
    if (!artifact || typeof artifact.file !== "string" || !artifact.file) continue;
    const dot = artifact.file.lastIndexOf(".");
    if (dot < 0) continue;
    const ext = artifact.file.slice(dot + 1);
    const key = assetKeyFor(String(artifact.os ?? ""), String(artifact.arch ?? ""), ext);
    if (!key) continue;
    assets[key] = resolveArtifactUrl(artifact.file, baseUrl);
    if (typeof artifact.size === "number") sizes[key] = artifact.size;
  }

  const version = typeof desktop.latest === "string" && desktop.latest ? desktop.latest : null;
  if (!version && Object.keys(assets).length === 0) return null;

  return {
    version,
    publishedAt: typeof m.updated_at === "string" ? m.updated_at : null,
    htmlUrl: `${baseUrl}/`,
    assets,
    sizes,
    mobile: parseMobileRelease(m.mobile, baseUrl),
  };
}

function parseMobileRelease(
  mobile: SelfHostedManifest["mobile"],
  baseUrl: string,
): MobileRelease | undefined {
  if (!mobile || typeof mobile !== "object") return undefined;
  const raw = Array.isArray(mobile.artifacts) ? mobile.artifacts : [];
  const artifacts: MobileDownloadArtifact[] = [];
  for (const artifact of raw) {
    if (!artifact || typeof artifact.file !== "string" || !artifact.file) continue;
    if (artifact.os && String(artifact.os).toLowerCase() !== "android") continue;
    const arch = typeof artifact.arch === "string" && artifact.arch ? artifact.arch : "unknown";
    artifacts.push({
      arch,
      url: resolveArtifactUrl(artifact.file, baseUrl),
      ...(typeof artifact.size === "number" ? { size: artifact.size } : {}),
      ...(typeof artifact.sha256 === "string" && artifact.sha256 ? { sha256: artifact.sha256 } : {}),
    });
  }
  const version = typeof mobile.latest === "string" && mobile.latest ? mobile.latest : null;
  if (!version && artifacts.length === 0) return undefined;
  return { version, artifacts };
}
