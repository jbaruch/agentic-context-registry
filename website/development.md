# Landing page

Use Node 24 LTS and npm in this directory. Run `npm ci` and `npm run dev` for local changes.

Run `npm run format:check`, `npm run lint` and `npm run typecheck` before building. They check the repository’s EditorConfig rules, run Oxlint with warnings treated as errors and check JavaScript and JSX with the workspace TypeScript version. Select that version in your editor to match CI.

Run `npm run build`, `npx playwright install --only-shell chromium` and `npm test` to check the production page. Serve the contents of `dist/` from a static host. Vite warns about the libraries’ "use client" directives. The entire bundle runs in the browser.

Renovate tracks npm versions except the UI SDK, because Liquid Glass requires exact UI SDK versions. Review the Liquid Glass GitHub archive pin monthly. Compare the license with `public/liquid-glass-license.txt` and set both UI SDK versions to the ones in its manifest. Regenerate the npm lock and run the browser tests after upgrades.

## Publishing

The [Website workflow](../.github/workflows/website.yml) builds and tests changes to this directory and the workflow itself. Pull requests run the checks. On `main`, the same workflow publishes the tested `website/dist/` artifact to [context.supply](https://context.supply/) through GitHub Pages. Run the workflow manually on `main` to republish it.

Keep GitHub Actions as the Pages source and manage the custom domain and HTTPS in [Pages settings](https://github.com/jbaruch/agentic-context-registry/settings/pages). Vite uses relative asset URLs so the build also works under a project path.
