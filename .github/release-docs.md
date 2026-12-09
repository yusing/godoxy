# Release the versioned GoDoxy docs

## Before tagging

1. Review the release notes, wiki copy and gallery against the actual candidate, including whether the docs should describe new behavior or keep it out of an older release line.
2. Publish the reviewed wiki commit first so the tag's wiki pin is fetchable. Pin it in GoDoxy and verify the exact candidate in a fresh checkout:
   ```sh
   git submodule update --init wiki goutils
   bun install --cwd scripts/update-wiki --frozen-lockfile
   bash scripts/check-release-wiki-pin
   ```
   The same preflight runs on main pushes. The check intentionally rejects a missing, mismatched or dirty wiki checkout. A passing pre-commit hook in a development checkout is not a substitute.
3. Tag the checked commit. Don't move a published tag to fix docs.

## After tagging

The **GoDoxy release docs** workflow validates the tagged docs, rebuilds the production wiki if needed, and checks the public selector and Setup Markdown. It verifies the new release comes from the tag's wiki commit, and checks the previous release line still works. Treat a red docs workflow as unfinished release work, even if binary and image jobs are green.

A maintainer with Vercel access sets up a Deploy Hook for **godoxy-wiki**, targeting its production branch (`main`), and saves the URL as the GitHub Actions secret `VERCEL_WIKI_DEPLOY_HOOK_URL` in the GoDoxy repository. Never put the URL in Git. Keep the wiki production build on `bun run build` so it refreshes the version manifest from the published tags.

If the hook isn't configured or fails, redeploy the current production wiki from Vercel and rerun **GoDoxy release docs** with the stable tag and **verify only**. Verify-only mode also supports older tags with a root wiki pin: it runs the checker from the workflow revision, not the old release. To verify directly from a checkout containing the checker (fetch tags first):

```sh
git fetch --tags
tag=v0.35.0
python3 scripts/check-release-docs.py "$tag" "$(git rev-parse "${tag}:wiki")"
```

If the newest tag on an existing line has no usable wiki pin, the picker can retain that line's older snapshot; that's availability protection, not validation of the new tag. If an already released tree pins the wrong docs, make the correction in a later patch release rather than quietly replacing the tag. A gallery pushed to wiki main is live on development docs; an existing stable snapshot stays pinned.
