# Landing page

Use the Node version pinned in the Website workflow and npm in this directory. Run `npm ci` and `npm run dev` for local changes.

Run `npm run format:check`, `npm run lint` and `npm run typecheck` before building. They check the repository’s EditorConfig rules, run Oxlint with warnings treated as errors and check JavaScript and JSX with the workspace TypeScript version. Select that version in your editor to match CI.

Run `npm run build`, `npx playwright install --only-shell chromium` and `npm test` to check the production page. Serve the contents of `dist/` from a static host. Vite warns about the libraries’ "use client" directives. The entire bundle runs in the browser.

Renovate tracks npm versions except the UI SDK, because Liquid Glass requires exact UI SDK versions. Review the Liquid Glass GitHub archive pin monthly. Compare the license with `public/liquid-glass-license.txt` and set both UI SDK versions to the ones in its manifest. Regenerate the npm lock and run the browser tests after upgrades.

## Publishing

The [Website workflow](../.github/workflows/website.yml) builds and tests the site. Pull requests run the checks. Website pushes to `main` copy the published `catalog.json` into the tested site before deploying to [context.supply](https://context.supply/).

The build job passes the tested static files to a separate catalog runner in a one-day Actions artifact. That runner validates the live snapshot with `acr-catalog -check` on carry-forward runs. Only HTTP 404 permits bootstrap. A fetch error, invalid prior or failed crawl stops deployment. An empty result publishes. A check that GitHub could not answer keeps the listing and its last verification time, so it still expires seven days after that. The [snapshot contract](../internal/catalog/catalog-json.md) lists every reason a listing is removed.

At 03:17 UTC daily, and when you start the workflow by hand on `main`, the catalog runner uses `ACR_CATALOG_TOKEN` for the crawl. Create a fine-grained PAT, choose **Public repositories (read-only)**, leave additional permissions empty and save it in [Actions secrets](https://github.com/jbaruch/agentic-context-registry/settings/secrets/actions). GitHub counts quota per account, so the crawl shares it with everything else that account does. A pass allows up to 400 requests against the hourly core quota and four code-search requests against a separate minute quota, plus up to two quota probes. It slows down as headroom shrinks and reserves 100 core requests. The run log reports request counts, remaining quota and alerts. With the secret unset, the workflow carries forward the live snapshot or deploys without one before first publication.

To retry a Pages failure after another publication, start a fresh Website run on `main`. With the secret set, it crawls again.

Keep GitHub Actions as the Pages source and manage the custom domain and HTTPS in [Pages settings](https://github.com/jbaruch/agentic-context-registry/settings/pages). Vite uses relative asset URLs so the build also works under a project path.
