// A change-request rule is a permit. It runs after the guards and decides only
// whether approval goes through a change request.
@id("unknown-impact")
permit (principal, action, resource)
when {
    context.effect.read_only == false &&
    (context.effect.reversibility == "unspecified" || context.guard_failed)
};
