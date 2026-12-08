import { afterEach, describe, expect, test } from "bun:test";
import {
  mkdtemp,
  mkdir,
  readdir,
  readFile,
  rm,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { md2mdx } from "./api-md2mdx";
import { rewriteImplMarkdown, syncImplDocs } from "./index";

describe("rewriteImplMarkdown", () => {
  test.each([
    ["../errs/#usage", "/docs/impl/goutils-errs#usage"],
    ["./nested", "/docs/impl/goutils-eventqueue-nested"],
    ["../errs/README.md", "/docs/impl/goutils-errs"],
    [
      "queue.go:12",
      "https://github.com/yusing/godoxy/blob/main/goutils/eventqueue/queue.go#L12",
    ],
  ])(
    "resolves package-relative links without swallowing source files: %s",
    (href, target) => {
      expect(rewriteImplMarkdown({
        md: `[target](${href})`,
        pkgPath: "goutils/eventqueue",
        dirPathToDocRoute: new Map([
          ["goutils/eventqueue", "/docs/impl/goutils-eventqueue"],
          ["goutils/errs", "/docs/impl/goutils-errs"],
          ["goutils/eventqueue/nested", "/docs/impl/goutils-eventqueue-nested"],
        ]),
        readmeRelToDocRoute: new Map([
          ["goutils/errs/README.md", "/docs/impl/goutils-errs"],
        ]),
        repoUrl: "https://github.com/yusing/godoxy",
      })).toBe(`[target](${target})`);
    },
  );

  test("uses a line anchor instead of appending the original fragment", () => {
    const rewritten = rewriteImplMarkdown({
      md: "# Feature\n\nFeature docs.\n\n## Usage\n\nSee [config](config.go:29#section).\n",
      pkgPath: "internal/feature",
      readmeRelToDocRoute: new Map(),
      dirPathToDocRoute: new Map(),
      repoUrl: "https://github.com/yusing/godoxy",
    });

    expect(rewritten).toContain(
      "https://github.com/yusing/godoxy/blob/main/internal/feature/config.go#L29",
    );
    expect(rewritten).not.toContain("#L29#section");
  });
});

describe("md2mdx", () => {
  test.each([
    "`Percentage`: values between 0 and 100",
    "Registry: keyed objects # not a YAML comment",
    '[links](https://example.com) and "quotes"',
    "null",
    "true",
    "123",
    "It's a path: C:\\tmp and <0",
    "*alias",
    "{mapping: value}",
  ])("preserves YAML-sensitive metadata: %s", (value) => {
    const mdx = md2mdx(`# ${value}\n\n${value}\n\n## Usage\n\nText.`);
    expect(Bun.YAML.parse(mdx.split("---")[1]!)).toEqual({
      title: value,
      description: value,
    });
  });

  test("omits an empty description", () => {
    expect(Bun.YAML.parse(md2mdx("# Title\n\n## Usage").split("---")[1]!))
      .toEqual({ title: "Title" });
  });

  test("converts markdown without any level-two heading", () => {
    const mdx = md2mdx([
      "# GoDoxy WebUI",
      "",
      "This is the frontend for [GoDoxy](https://github.com/yusing/godoxy).",
      "",
      "Production builds write static client assets to `dist/client`.",
      "",
    ].join("\n"));

    const metadata = Bun.YAML.parse(mdx.split("---")[1]!) as { title: string; description: string };
    expect(metadata.title).toBe("GoDoxy WebUI");
    expect(metadata.description).toContain(
      "This is the frontend for [GoDoxy](https://github.com/yusing/godoxy)",
    );
    expect(mdx).not.toContain("## ");
  });

  test("writes wrapped descriptions as valid frontmatter", () => {
    const mdx = md2mdx([
      "# internal/health/monitor",
      "",
      "Route health monitor construction, scheduling, last-seen tracking, and status",
      "change notifications.",
      "",
      "## Overview",
      "",
      "Details.",
      "",
    ].join("\n"));

    const metadata = Bun.YAML.parse(mdx.split("---")[1]!) as { description: string };
    expect(metadata.description).toBe(
      "Route health monitor construction, scheduling, last-seen tracking, and status change notifications",
    );
    expect(mdx).not.toContain("\nchange notifications\n");
  });
});

describe("syncImplDocs", () => {
  const tempDirs: string[] = [];

  afterEach(async () => {
    while (tempDirs.length > 0) {
      const dir = tempDirs.pop();
      if (dir) {
        await rm(dir, { force: true, recursive: true });
      }
    }
  });

  test("ignores README files under scripts/", async () => {
    const repoRoot = await mkdtemp(path.join(os.tmpdir(), "update-wiki-repo-"));
    const wikiRoot = await mkdtemp(path.join(os.tmpdir(), "update-wiki-docs-"));
    tempDirs.push(repoRoot, wikiRoot);

    const scriptReadmeDir = path.join(repoRoot, "scripts", "minify");
    const includedReadmeDir = path.join(repoRoot, "internal", "feature");
    await mkdir(scriptReadmeDir, { recursive: true });
    await mkdir(includedReadmeDir, { recursive: true });
    await writeFile(
      path.join(scriptReadmeDir, "README.md"),
      ["# minify", "", "This README should be ignored."].join("\n"),
      "utf8",
    );
    await writeFile(
      path.join(includedReadmeDir, "README.md"),
      ["# Feature", "", "Feature docs.", "", "## Usage", "", "Hello.", ""].join(
        "\n",
      ),
      "utf8",
    );

    await syncImplDocs(repoRoot, wikiRoot);

    const implDir = path.join(wikiRoot, "content", "docs", "impl");
    const files = await readdir(implDir);
    expect(files).toContain("internal-feature.mdx");
    expect(files).not.toContain("scripts-minify.mdx");
  });

  test("ignores README files under webui/", async () => {
    const repoRoot = await mkdtemp(path.join(os.tmpdir(), "update-wiki-repo-"));
    const wikiRoot = await mkdtemp(path.join(os.tmpdir(), "update-wiki-docs-"));
    tempDirs.push(repoRoot, wikiRoot);

    const readmeDir = path.join(repoRoot, "webui");
    await mkdir(readmeDir, { recursive: true });
    await writeFile(
      path.join(readmeDir, "README.md"),
      [
        "# GoDoxy WebUI",
        "",
        "This is the frontend for [GoDoxy](https://github.com/yusing/godoxy).",
        "",
        "Production builds write static client assets to `dist/client`.",
        "",
      ].join("\n"),
      "utf8",
    );

    await syncImplDocs(repoRoot, wikiRoot);

    const implDir = path.join(wikiRoot, "content", "docs", "impl");
    const files = await readdir(implDir);
    expect(files).not.toContain("webui.mdx");
  });

  test("writes links under docs and removes orphaned generated docs", async () => {
    const repoRoot = await mkdtemp(path.join(os.tmpdir(), "update-wiki-repo-"));
    const wikiRoot = await mkdtemp(path.join(os.tmpdir(), "update-wiki-docs-"));
    tempDirs.push(repoRoot, wikiRoot);

    const readmeDir = path.join(repoRoot, "internal", "feature");
    await mkdir(readmeDir, { recursive: true });
    const apiDir = path.join(repoRoot, "internal", "api", "v1");
    await mkdir(apiDir, { recursive: true });
    await writeFile(path.join(apiDir, "README.md"), "# API\n\n## Public route URLs\n\nContract.");
    await writeFile(
      path.join(readmeDir, "README.md"),
      [
        "# Feature",
        "",
        "Feature docs.",
        "",
        "## Usage",
        "",
        "See [config](config.go:29#section).",
        "See [API URL contract](../api/v1/README.md#public-route-urls).",
        "",
      ].join("\n"),
      "utf8",
    );

    const implDir = path.join(wikiRoot, "content", "docs", "impl");
    await mkdir(implDir, { recursive: true });
    await writeFile(path.join(implDir, "orphan.mdx"), "stale", "utf8");

    await syncImplDocs(repoRoot, wikiRoot);

    const generated = path.join(implDir, "internal-feature.mdx");
    const content = await readFile(generated, "utf8");
    expect(content).toContain(
      "https://github.com/yusing/godoxy/blob/main/internal/feature/config.go#L29",
    );
    expect(content).toContain(
      "[API URL contract](/docs/impl/internal-api-v1#public-route-urls)",
    );

    const files = await readdir(implDir);
    expect(files).toContain("internal-feature.mdx");
    expect(files).not.toContain("orphan.mdx");
  });

  test("checkOnly reports drift and orphans without modifying wiki files", async () => {
    const tmp = await mkdtemp(path.join(os.tmpdir(), "godoxy-wiki-check-"));
    const repoRoot = path.join(tmp, "repo");
    const wikiRoot = path.join(tmp, "wiki");
    const pkgDir = path.join(repoRoot, "internal", "sample");
    const implDir = path.join(wikiRoot, "content", "docs", "impl");
    await mkdir(pkgDir, { recursive: true });
    await mkdir(implDir, { recursive: true });
    await writeFile(path.join(pkgDir, "README.md"), "# Sample\n\nInitial.\n", "utf8");
    await writeFile(path.join(implDir, "orphan.mdx"), "stale", "utf8");

    const before = await syncImplDocs(repoRoot, wikiRoot, { checkOnly: true });
    expect(before.drifted).toEqual(["internal-sample.mdx"]);
    expect(before.orphaned).toEqual(["orphan.mdx"]);
    expect(await readdir(implDir)).toEqual(["orphan.mdx"]);

    await syncImplDocs(repoRoot, wikiRoot);
    const after = await syncImplDocs(repoRoot, wikiRoot, { checkOnly: true });
    expect(after.drifted).toEqual([]);
    expect(after.orphaned).toEqual([]);
  });
});
