// Any change to a production target goes through a change request.
@id("production-change")
permit (principal, action, resource)
when {
    context.effect.read_only == false &&
    resource.environment == "production"
};
