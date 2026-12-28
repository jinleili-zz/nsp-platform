#!/bin/sh
# Run from the business module with the same Go workspace as go build.
# For a versioned dependency, pass a trusted local clone containing the release.
set -eu

module=github.com/jinleili-zz/nsp-platform
source=$(go list -m -f '{{with or .Replace .}}{{if .Version}}{{.Path}}@{{.Version}}{{else}}{{.Dir}}{{end}}{{end}}' "$module")
case "$source" in
    /*)
        repo=$source
        ref=HEAD
        ;;
    *@v*)
        repo=${1:?Pass the Git checkout of the selected platform module}
        version=${source##*@}
        ref=refs/tags/$version
        # Go pseudo-versions end in a timestamp and a short Git revision.
        short=$(printf '%s\n' "$version" | sed -nE 's/^v[0-9]+\.[0-9]+\.(0-|[0-9]+-([0-9A-Za-z.-]+\.)?0\.)[0-9]{14}-([0-9a-f]{12})(\+incompatible)?$/\3/p')
        if [ -n "$short" ]; then ref=$short; fi
        ;;
    *)
        echo "Cannot resolve platform source: $source" >&2
        exit 1
        ;;
esac

# Never silently use an enclosing business repository's HEAD.
if [ ! -d "$repo/.git" ] && [ ! -f "$repo/.git" ]; then
    echo "Expected a platform Git checkout at $repo" >&2
    exit 1
fi
if ! commit=$(git -C "$repo" rev-parse --verify --quiet "$ref^{commit}"); then
    echo "Cannot resolve $ref to a Git commit in $repo" >&2
    exit 1
fi
declared=$(git -C "$repo" show "$commit:go.mod" | awk '$1 == "module" {print $2}')
if [ "$declared" != "$module" ] && [ "$declared" != "${source%@*}" ]; then
    echo "Unexpected module at $ref in $repo: $declared" >&2
    exit 1
fi
if [ "$ref" = HEAD ]; then
    changes=$(git -C "$repo" status --porcelain)
    if [ -n "$changes" ]; then commit=$commit-dirty; fi
fi
printf '%s\n' "-X $module/version.gitCommit=$commit"
