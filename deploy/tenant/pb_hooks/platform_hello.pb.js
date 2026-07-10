// Platform hook (operator-owned, baked into the tenant image and re-seeded on
// every boot; the platform_ prefix is reserved from tenant hook syncs).
//
// Demonstrates PocketBase's JS template rendering: it composes the shared
// views/layout.html with views/hello.html and renders a server-side "Hello
// world" page showing the instance's App name and App base URL (both read from
// the live PocketBase settings; the base URL is set from PB_APP_URL by
// platform_appurl.pb.js at bootstrap).
//
// __hooks is the absolute path to the hooks directory on the volume, so the
// views/ subdir must be materialized alongside this file (see the supervisor's
// recursive seed).
routerAdd("GET", "/platform/hello", (e) => {
    const settings = $app.settings()
    const html = $template.loadFiles(
        `${__hooks}/views/platform_layout.html`,
        `${__hooks}/views/platform_hello.html`,
    ).render({
        appName: settings.meta.appName,
        appURL: settings.meta.appURL,
    })
    return e.html(200, html)
})
