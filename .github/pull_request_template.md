## What and why

<!-- One or two sentences. Link the issue. -->

Closes #

## How

<!-- Key design points, interfaces added or changed, anything a reviewer should look at first. -->

## Testing

<!-- Which tests prove the acceptance criteria? Anything verified manually (dev fleet, Pi rig)? -->

## Checklist

- [ ] Acceptance criteria in the issue are all met
- [ ] `make check` passes locally
- [ ] Tests cover new behaviour, including failure paths
- [ ] No architectural invariant in `CLAUDE.md` is broken
- [ ] New dependencies added to `docs/dependencies.md` with justification (or none)
- [ ] ADR added for any significant decision (or none needed)
- [ ] Docs updated (package docs, `docs/PLAN.md` if the design changed)
- [ ] Security-sensitive area (tunnel, certs, envelopes, BMC, model input, policy)? If so, `/security-review` was run
