
# Configuration parameters

Parameters are in the `zoekt` section of the git-config.

* `name`: name of the repository, typically HOST/PATH, eg. `github.com/hanwen/usb`.

* `web-url`: base URL for linking to files, commits, and the repository, eg.
`https://github.com/hanwen/usb`

* `web-url-type`: code host used to generate links. Supported values are
  `azuredevops`, `bitbucket-cloud`, `bitbucket-server`, `cgit`, `gitea`,
  `github`, `gitiles`, `gitlab`, `gitweb`, and `source.bazel.build`.

* `github-stars`, `github-forks`, `github-watchers`,
  `github-subscribers`: counters for github interactions

## Examples

### gitea

Clone a remote repository and add the indexer configuration.

```sh
git clone --bare https://codeberg.org/Codeberg/Community
cd Community.git
git config zoekt.web-url-type gitea
git config zoekt.web-url https://codeberg.org/Codeberg/Community
git config zoekt.name codeberg.org/Codeberg/Community
```

The tail of the git *config* should then contain:

```ini
[zoekt]
	web-url-type = gitea
	web-url = https://codeberg.org/Codeberg/Community
	name = codeberg.org/Codeberg/Community
```

The *Community.git* repository can then be indexed with `zoekt-git-index`

```sh
zoekt-git-index -branches main -index /data/index -repo_cache /data/repos Community.git
```

# Indexing with limited memory

If `zoekt-git-index` runs out of memory, try building one shard at a time
and reducing the amount of input buffered per shard. For example, to
rebuild an existing index with a 16 MiB threshold:

```sh
zoekt-git-index -index /data/index -incremental=false \
  -parallelism 1 -shard_limit 16777216 /path/to/repo
```

* `-parallelism` controls concurrent shard builds (default 4). Lowering it
  can reduce peak memory at the cost of indexing throughput.
* `-shard_limit` sets a threshold in bytes (default 100 MiB). The builder
  checks it after adding each document. Smaller thresholds can produce
  more shards without lowering the per-file size limit (`-file_limit`).
  The threshold does not cap memory use or the size of the index on disk.
* `-incremental=false` forces a rebuild. Changing only the shard threshold
  or parallelism can otherwise leave an unchanged repository's index as is.

If you also set [`GOMEMLIMIT`](https://go.dev/doc/gc-guide#Memory_limit),
leave room for Git and other processes in the container. This is a soft
limit on memory managed by the Go runtime.

# Cat-file and partial clones

`zoekt-git-index` reads blobs from the main repository through a pipelined
`git cat-file --batch` process; submodule blobs still use go-git. Set
`ZOEKT_DISABLE_CATFILE_BATCH=true` to read all blobs through go-git instead.

In a partial clone, Git can fetch missing objects from a promisor remote on
demand. Even `cat-file --filter=blob:limit=...` can fetch a missing blob to learn
its size before excluding it from the output. The resulting `git index-pack`
subprocess can use memory proportional to the uncompressed blob size, even
though Zoekt skips the file.

With Git 2.45 or newer, set `GIT_NO_LAZY_FETCH=1` when running `zoekt-git-index`
to index only locally available content. Programs that call `gitindex` as a
library can pass it in `gitindex.Options.GitEnv` instead of setting it in their
own environment. Fetch all content you want indexed
first, including any large-file exceptions. Disabling lazy fetching on an
arbitrary partial clone can otherwise omit wanted content from search results.

Without lazy fetching, cat-file reports absent blobs as `missing`, not
`excluded`, because their sizes are unknown locally. Both Zoekt blob readers
assume missing blobs were omitted by a size filter and preserve the filename with
the explanation `NOT-INDEXED: exceeds the maximum size limit`. This keeps the
user-visible reason consistent when switching readers; it is not a size check,
so objects missing for other reasons receive the same explanation. The cat-file
reader also logs one count of missing files per repository indexing pass.
