Forked from https://github.com/clastix/kamaji@26.12.4-edge / d0c56578b9d77f9dd3071a24f685d554dba5a6ba to prevent an import of Kamaji as library to:

1. Use strong types for Kamaji objects.
2. Avoid adding a large number of dependencies to the go.mod.
3. Allow the DPF operator to keep Kubernetes library versions independent of the Kamaji versions.

Copying the API was done via `hack/scripts/go-sync-third-party-forks.sh`.
