Triage the issue "{{ inputs.repository.title }}".

{{ inputs.issue_body }}

The issue is at {{ inputs.issue_url }}.

Decide whether it needs a code change at all, and if so which workflow suits it
best.

Read only as much as you need to judge this. A title or body that is purely
conversational, administrative, or already resolved needs no code change.

If it does need a change, the workflow is a real decision, not a formality. Check
whether the repository already has a settled design for what is being asked (a
design document, an approved plan, an existing implementation to extend). If it
does not, and the request is not a defect, choose feasibility: it writes a design
document for an operator to approve, which is cheaper than an implementation
built on a guess. Choose tdd when there is an observable wrong behaviour a test
can reproduce first. Choose implement only when the change is well understood and
its shape is already clear.

Name the labels the issue should carry, at least one and at most three, and prefer
labels the repository already uses. The labels report what you found: a kind such
as bug, feature or question, and the area of the code it touches.
