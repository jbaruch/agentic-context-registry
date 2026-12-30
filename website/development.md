# Landing page

Use the Node version pinned in the Website workflow and npm in this directory. Run `npm ci` and `npm run dev` for local changes.

Run `npm run format:check`, `npm run lint` and `npm run typecheck` before building. They check the repository’s EditorConfig rules, run Oxlint with warnings treated as errors and check JavaScript and JSX with the workspace TypeScript version. Select that version in your editor to match CI.

Run `npm run build`, `npx playwright install --only-shell chromium` and `npm test` to check the production page. Serve the contents of `dist/` from a static host. Vite warns about the libraries’ "use client" directives. The entire bundle runs in the browser.

Renovate tracks npm versions except the UI SDK, because Liquid Glass requires exact UI SDK versions. Review the Liquid Glass GitHub archive pin monthly. Compare the license with `public/liquid-glass-license.txt` and set both UI SDK versions to the ones in its manifest. Regenerate the npm lock and run the browser tests after upgrades.

## Publishing

The [Website workflow](../.github/workflows/website.yml) builds and tests the site. Pull requests run the checks. Website pushes and manual runs on `main` copy the published `catalog.json` into the tested site before deploying to [context.supply](https://context.supply/).

At 03:17 UTC daily, the workflow refreshes that snapshot with a crawler-only fine-grained PAT stored as `ACR_CATALOG_TOKEN` in [Actions secrets](https://github.com/jbaruch/agentic-context-registry/settings/secrets/actions). With the secret unset, the site still deploys. An HTTP 404 permits the first crawl. Other fetch errors, a corrupt prior, a failed crawl or an empty result stop publication. Check the Website run log for the crawler's request counts, remaining quota and alerts.

Keep GitHub Actions as the Pages source and manage the custom domain and HTTPS in [Pages settings](https://github.com/jbaruch/agentic-context-registry/settings/pages). Vite uses relative asset URLs so the build also works under a project path.
