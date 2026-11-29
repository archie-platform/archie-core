// An irreversible change to a path outside a scratch or cache directory is
// refused outright. Actions that take no path are not affected.
@id("no-irreversible-outside-scratch")
forbid (principal, action, resource)
when {
    context.effect.read_only == false &&
    context.effect.reversibility == "irreversible" &&
    context.input has path &&
    !(context.input.path like "/tmp/*") &&
    !(context.input.path like "/var/tmp/*") &&
    !(context.input.path like "/var/cache/*")
};
