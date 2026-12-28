import { describe, expect, it } from "vitest";
import {
  DEFAULT_DOWNLOAD_BASE_URL,
  parseSelfHostedRelease,
  resolveArtifactUrl,
} from "./download-source";

const MANIFEST_URL = `${DEFAULT_DOWNLOAD_BASE_URL}/manifest.json`;

describe("resolveArtifactUrl", () => {
  it("resolves relative paths against the feed base", () => {
    expect(resolveArtifactUrl("desktop/app.exe", "http://host:30890/downloads/")).toBe(
      "http://host:30890/downloads/desktop/app.exe",
    );
    expect(resolveArtifactUrl("/desktop/app.exe", "http://host:30890/downloads")).toBe(
      "http://host:30890/downloads/desktop/app.exe",
    );
  });

  it("keeps absolute URLs untouched", () => {
    expect(resolveArtifactUrl("https://cdn.example.com/app.exe", "http://host/downloads")).toBe(
      "https://cdn.example.com/app.exe",
    );
  });
});

describe("parseSelfHostedRelease", () => {
  it("maps desktop artifacts onto download-page asset keys", () => {
    const release = parseSelfHostedRelease(
      {
        updated_at: "2026-12-25T00:00:00Z",
        source: { base_url: "http://host:30890/downloads" },
        desktop: {
          latest: "0.14.3",
          artifacts: [
            { os: "windows", arch: "x64", file: "desktop/win.exe", size: 10 },
            { os: "macos", arch: "arm64", file: "desktop/mac.dmg", size: 20 },
            { os: "linux", arch: "amd64", file: "desktop/linux.AppImage", size: 30 },
            { os: "linux", arch: "arm64", file: "desktop/linux.rpm", size: 40 },
          ],
        },
      },
      MANIFEST_URL,
    );

    expect(release).not.toBeNull();
    expect(release?.version).toBe("0.14.3");
    expect(release?.publishedAt).toBe("2026-12-25T00:00:00Z");
    expect(release?.htmlUrl).toBe("http://host:30890/downloads/");
    expect(release?.assets).toEqual({
      winX64Exe: "http://host:30890/downloads/desktop/win.exe",
      macArm64Dmg: "http://host:30890/downloads/desktop/mac.dmg",
      linuxAmd64AppImage: "http://host:30890/downloads/desktop/linux.AppImage",
      linuxArm64Rpm: "http://host:30890/downloads/desktop/linux.rpm",
    });
    expect(release?.sizes).toEqual({
      winX64Exe: 10,
      macArm64Dmg: 20,
      linuxAmd64AppImage: 30,
      linuxArm64Rpm: 40,
    });
  });

  it("falls back to the manifest directory when source.base_url is absent", () => {
    const release = parseSelfHostedRelease(
      {
        desktop: {
          latest: "1.0.0",
          artifacts: [{ os: "windows", arch: "x64", file: "desktop/win.exe" }],
        },
      },
      MANIFEST_URL,
    );

    expect(release?.assets.winX64Exe).toBe(
      "http://192.168.28.177:30890/downloads/desktop/win.exe",
    );
  });

  it("ignores unknown platforms/extensions", () => {
    const release = parseSelfHostedRelease(
      {
        desktop: {
          latest: "1.0.0",
          artifacts: [
            { os: "windows", arch: "x64", file: "desktop/win.msi" },
            { os: "windows", arch: "x64", file: "desktop/notes.txt" },
            { os: "freebsd", arch: "amd64", file: "desktop/x.AppImage" },
          ],
        },
      },
      MANIFEST_URL,
    );

    expect(release?.version).toBe("1.0.0");
    expect(release?.assets).toEqual({});
  });

  it("maps the mobile section into Android artifacts", () => {
    const release = parseSelfHostedRelease(
      {
        desktop: {
          latest: "1.0.0",
          artifacts: [{ os: "windows", arch: "x64", file: "desktop/win.exe" }],
        },
        mobile: {
          latest: "0.6.161",
          artifacts: [
            {
              version: "0.6.161",
              os: "android",
              arch: "arm64-v8a",
              file: "mobile/0.6.161/app-arm64.apk",
              sha256: "abc",
              size: 123,
            },
            { os: "ios", arch: "arm64", file: "mobile/app.ipa" },
          ],
        },
      },
      MANIFEST_URL,
    );

    expect(release?.mobile).toEqual({
      version: "0.6.161",
      artifacts: [
        {
          arch: "arm64-v8a",
          url: "http://192.168.28.177:30890/downloads/mobile/0.6.161/app-arm64.apk",
          size: 123,
          sha256: "abc",
        },
      ],
    });
  });

  it("returns null when there is no desktop section or release data", () => {
    expect(parseSelfHostedRelease(null, MANIFEST_URL)).toBeNull();
    expect(parseSelfHostedRelease({ mobile: {} }, MANIFEST_URL)).toBeNull();
    expect(parseSelfHostedRelease({ desktop: { artifacts: [] } }, MANIFEST_URL)).toBeNull();
  });
});
