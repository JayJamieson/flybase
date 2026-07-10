// Platform hook: set the PocketBase Application URL from PB_APP_URL so that
// email links and OAuth2 redirects point at the tenant's public URL instead of
// the localhost default. Injected by the control plane at provision time.
onBootstrap((e) => {
    e.next()
    const want = $os.getenv("PB_APP_URL")
    if (!want) {
        return
    }
    const settings = $app.settings()
    if (settings.meta.appURL !== want) {
        settings.meta.appURL = want
        $app.save(settings)
    }
})
