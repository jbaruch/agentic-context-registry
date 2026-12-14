# Landing page

Use Node 22.12+ and npm in this directory. Run `npm ci` and `npm run dev` for local changes.

Run `npm run build`, `npx playwright install chromium` and `npm test` to check the production page. Serve the contents of `dist/` from a static host. Vite warns about the libraries’ "use client" directives. The entire bundle runs in the browser.

Renovate tracks npm versions. Review the Liquid Glass GitHub archive pin monthly. Keep the commit in the install example aligned with the package URL, compare the license with `public/liquid-glass-license.txt` and check both UI SDK versions against the upstream manifest. Regenerate the npm lock and run the browser tests after upgrades.
