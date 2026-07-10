// Platform hook (operator-owned, baked into the tenant image and re-seeded on
// every boot). The platform_ prefix is reserved: tenant hook syncs never
// remove or overwrite it. Exposes a tiny route to confirm hooks are loading.
routerAdd("GET", "/platform/whoami", (e) => {
    return e.json(200, { instance: $os.getenv("INSTANCE_NAME") })
})
