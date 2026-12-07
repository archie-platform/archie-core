# Files

- [Binary startup, config and the owner-setup gate](binary-startup.md) - The path archie takes from flag parsing to serving requests, why nothing operational starts until owner setup commits, how boot steps retry instead of exiting, and how the process shuts down.
- [The HTTP API, authentication and streaming](http-api.md) - How the single Huma API is built on one ServeMux, how every operation declares who may call it, how authentication, authorization and cross-origin protection run before each handler, how the OpenAPI document is generated from those same registrations, and how live updates reach the dashboard.
- [The six services the single binary replaces](legacy-services.md)
- [Repository layout and module boundaries](repository-layout.md) - How the single binary is laid out, what a module looks like, which packages may import which, and how depguard turns those rules into a gate that fails rather than a convention that drifts.
