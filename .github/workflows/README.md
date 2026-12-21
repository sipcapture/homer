# Workflows

`actions.lock` records the commit of every action these workflows use. After you add a workflow or change a `uses:` line, run `gh actions-lock` at the repository root and commit the lockfile with the change. It is a GitHub CLI extension: `gh extension install github/gh-actions-lock`. An action without an entry in it fails at run time. See [Locking workflow dependencies](https://docs.github.com/en/actions/how-tos/secure-your-work/lock-workflow-dependencies).
