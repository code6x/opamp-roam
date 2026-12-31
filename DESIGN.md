# opamp-roam: design

A small [OpAMP](https://opentelemetry.io/docs/specs/opamp/) server for OpenTelemetry agents that come and go: phones,
car units, laptops, devices behind a router. Git holds the configs. The server pulls them, sends each agent its own
config, and shows which agent runs which commit.

One static program. No database, no web page, no port open for git.

## Rules

1. **Git is the wanted state.** The server pulls it. Nothing else changes a config.
2. **An agent that is away is normal,** not an error. It keeps its last state, and a new config for it is `waiting`.
   When it comes back it gets the newest config only, not the ones in between.
3. **A commit is used as a whole or not at all.** All agents are rendered and checked first. After a bad commit the last
   good one stays in use, also after a restart, and also when git cannot be reached.
4. **The login says who an agent is.** Never what the agent says about itself (instance UID, attributes).
5. **A commit cannot give itself more rights.** What a commit may set is in the server config, which is not read from
   the followed folder.
6. **The config has a fingerprint, the commit is only its origin.** A commit that does not change the config of an agent
   changes nothing for it.
7. **Received, applied and healthy are three things.** They are never shown as one.
8. **No secrets** in the followed repo, in a log, in a metric, in an error text or on a command line.
9. **A status sink never stops the server.** When GitHub is down, agents still get their config.

## Words

- **agent**: one login, with a fixed name (`[a-z0-9][a-z0-9-]{0,62}`).
- **profile**: a type of agent: which files it gets, and what they may set.
- **group**: a name for some agents of a profile, for settings they share.
- **layer**: `base`, then each group in the order of the list, then the agent. Later wins.
- **revision**: the commit (for a folder: the SHA-256 of its content).

## Server config

One YAML file. An unknown key is an error.

```yaml
version: 1
listen: 127.0.0.1:4320            # OpAMP: WebSocket and HTTP on the same path
path: /v1/opamp
tls: {cert_file: /etc/opamp-roam/cert.pem, key_file: /etc/opamp-roam/key.pem}   # optional: else a proxy does TLS
status_listen: 127.0.0.1:4321     # /metrics, /status (JSON), /healthz. No login: keep it local. Empty: off
state_dir: /var/lib/opamp-roam
tokens_dir: /etc/opamp-roam/tokens   # one file for each agent, its name is the name of the agent
source:                            # exactly one of git and folder
  git:
    url: https://github.com/example/device-configs.git
    branch: main
    dir: configs                   # the folder in the repo; empty: all of it
    token_file: /etc/opamp-roam/git-token     # https. Or ssh: key_file and known_hosts_file
  # folder: /srv/configs
  poll: 1m
profiles:
  android:
    files:
      - file: config.json          # the name in the repo
        key: ""                    # the name in the OpAMP config map
        type: application/json     # the content type
        merge: true                # objects of the layers are merged; false: the last layer wins as a whole file
        allow:                     # what a commit may set, or the word `all`
          - collectors.*.enabled
          - battery_save
agents:
  phone-a: {profile: android, groups: [phones]}
sinks:
  github: {repository: example/device-configs, token_file: /etc/opamp-roam/github-token}   # optional
```

## Folder that is followed

```text
configs/
  android/                   the profile
    base/config.json
    groups/phones/config.json
    agents/phone-a/config.json
```

Only files that the profile names, groups that an agent is in, and agents that the server config has may be there. All
else is an error, so a typing mistake is found and not ignored. `README.md` is allowed in each folder. Symlinks,
submodules, a file over 256 KiB (for a merged file: all its layers together) and more than 4 MiB in all are errors.

A file that no layer has is not sent. An agent without any file gets no offer: it keeps what it has. (An empty config map
would stop an OpenTelemetry Collector.) To take all settings away, send an empty object: `{}`.

## Merge

For JSON (`application/json`) and YAML (`application/yaml`, `text/yaml`, `application/x-yaml`): objects are merged at
every depth. A list, a text, a number, a boolean or `null` replaces what was there. This is what the OpenTelemetry Collector does with its
own files. `null` is a value: it does not delete.

- JSON is written again with sorted keys. Numbers stay as they are written.
- YAML with one layer is sent byte for byte. With more layers it is merged as nodes, so a value keeps its style and tag;
  comments may get lost.
- The same key twice in one object is an error in both; for YAML also two spellings of one key (`1` and `0x1`). So are
  more than one YAML document, lines that start with `%`, and a nesting over 64.
- Any other type cannot be merged (`merge: true` is an error).

A YAML file that the server merges, or checks against a list in `allow`, has strict rules, so that every YAML reader sees
the same: no anchor, alias or `<<`, and each key is a text. A key that some YAML versions read as something else (`on`,
`yes`, `~`, `1_000`) needs quotes. Such a file has 50,000 keys and values at most, and
none of the rare line breaks U+0085, U+2028 and U+2029. The rules are the same for one layer
and for more. A YAML file with `merge: false` and `allow: all` is sent as it is.

## Allow list

Each value of the rendered file has a path of keys. It must match an entry, else the commit is refused. An entry is a
text with `.` between the keys, or a YAML list of keys for keys with a dot. `*` is any one key. An entry allows the path
and all below it. A list is one value. An empty object is a value too. Letter case counts.

`allow` has no default. For a type that the server cannot read it can only be `all`.

A file with a list in `allow` may also not have a key with `::` or a value with `${`: an OpenTelemetry Collector splits
the first, and puts a file or a variable of the device in place of the second.

The check runs on the rendered file of each agent, and on each layer file alone, so a wrong key is found also when a
later layer hides it.

## Source

When the server config names another source, the wanted configs and the revisions are forgotten, but not what each agent
runs or refused.

Every `poll` the server looks for a new revision. The time between two tries grows to 10 minutes while the source fails.

- **git**: the `git` program, version 2.32 or newer, on a bare repo in `state_dir`, depth 1. Files are read from the
  objects (`ls-tree`, `cat-file`): no checkout, no filters, no hooks. The token goes in through the environment, never on
  the command line. Config of the system and of the user is not read. `http.followRedirects` is off, and only `https`,
  `ssh` and (for tests) `file` are allowed.
- **folder**: read twice; used only when both are the same.

A try to render a revision is counted in `state_dir` before it starts, together with the version of the program. When
two tries did not end, because the program was killed, the revision is refused until the program has another version. So
a commit cannot stop the server for good, and one power cut does no harm. The git cache is made new when it grows over 64 MiB, and
a fetch that brings more than that is stopped.

The files of the last good revision are kept in `state_dir`, with the source they came from: another `url`, `branch`,
`dir` or `folder` does not use them. After a start they are checked again with the server config
of now. When they do not pass, nothing is offered until a good revision comes.

## Login

`Authorization: Basic` with the name of the agent and its token, or `Authorization: Bearer` with the token alone. Tokens
have 20 characters at least, and two agents cannot have the same one. Compared in constant time. The files are read again
every minute, so a new token needs no restart. A wrong login gets 401 at
once, and the connection is closed. Tokens are long and random, so there is nothing to guess and nothing to slow down.

## OpAMP

- **Fingerprint** (`config_hash`): SHA-256 over the files sorted by key, each as key, type and body, each with its length.
- **An offer goes out** when the agent accepts remote config and the hash it reported last is another one than the
  wanted one. A hash that the agent refused stays `refused` until it
  applies it, or until another config is wanted and the agent answered that one. It is offered again after an hour, and
  each time the pause is twice as long, one day at most. A new config goes to a connected WebSocket at once, and to
  an HTTP agent with its next poll.
- **State is per login.** The agent leaves out what did not change, so the last value of each part is kept. When a sequence number is
  missing, or the server knows nothing of this instance, it asks for the full state, and again after a growing pause until
  the state is complete. This holds up an offer for 10 seconds at most. A question that stays
  open for a minute makes the health unknown. So an agent that polls seldom can be `applied` until its next message.
- **A new connection of the same agent** closes the older one: a roaming device often comes back before the old
  connection is found dead.
- **Not used:** connection settings offers, packages, commands, custom messages.
- Limits: 1 MiB for a message, 4 connections for one agent (a fifth closes the oldest), 10 seconds for the header,
  2000 connections in all. For more protection the server needs a proxy in front of it.

## State of an agent

| State | When |
|---|---|
| `none` | no config for it in git |
| `waiting` | the wanted config is not confirmed: the agent is away, did not answer yet, or got another config after its last report |
| `applied` | it reported the wanted hash as applied, but is not healthy, or its health is not known now |
| `active` | applied, and healthy (or it does not report its health) |
| `refused` | it reported `FAILED` for the wanted hash; its reason is kept |

An agent that reports an empty hash runs nothing from this server.

Kept for each agent: wanted hash and the revision that brought it, the hash and revision that it runs, state, reason,
health text, connected or not, last contact, version of the agent. In `state_dir`, written with a rename.

## Where it is shown

- **Log**: one line for each change of a state.
- **`/status`** (JSON) and the command `opamp-roam status`: a table of all agents.
- **`/metrics`**: Prometheus text.
- **GitHub deployments** (optional): one environment for each agent. The deployment is made for the revision that brought
  the wanted config: `queued` while the agent is away, `in_progress` when offered or applied but not healthy, `success`
  when active, `failure` when refused. A deployment that a newer one replaced before it was applied becomes `inactive`.
  The sink compares what is posted with what is true and posts the difference: nothing is lost when GitHub is down, and
  nothing is posted twice after a restart. After a write with no answer it reads what GitHub has. An agent that is taken out of
  the server config gets `inactive`. The texts are fixed ones: what an agent writes about an error can hold something
  private, so it is only in `/status`, never in the log, the metrics or on GitHub. One request at a time, a second between two writes, and it obeys the limits
  that GitHub answers. The followed repo must have no workflow that runs on deployments.

## Commands

- `opamp-roam serve --config FILE`
- `opamp-roam check --config FILE [--dir DIR]`: checks the server config, and the folder with it. For CI.
- `opamp-roam diff --config FILE [--old-config FILE] --old DIR --new DIR [--markdown]`: what changes for which agent. For a comment on a pull request.
- `opamp-roam status [--url URL]`
- `opamp-roam version`

`check` and `diff` need no token files and no network.

## Not planned

A web page, approvals (a tool like [pullgate](https://github.com/code6x/pullgate) can apply the server config, or fill the
folder, after an approval), rollouts in steps (use a group and two commits), templates, updates of agents.
