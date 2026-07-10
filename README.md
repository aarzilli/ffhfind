# ffhfind

Query your Firefox browsing history in plain English.

`ffhfind` takes a natural-language question, asks an LLM to translate it into a
SQLite query against your Firefox history database (`places.sqlite`), runs the
query, and opens the results as an HTML table in your browser.

```
$ ffhfind "how many times did I visit github last week"
```

## Requirements

- Linux (the profile lookup and `xdg-open` are Linux-oriented).
- Firefox with a history database. Both the standard
  (`~/.mozilla/firefox`) and snap (`~/snap/firefox/common/.mozilla/firefox`)
  locations are searched.
- An LLM API key (see below).
- Go 1.26+ and a C compiler to build.

## Installing

```
go install github.com/aarzilli/ffhfind
```

## API keys

An LLM API key must be set in the environment. The first one found is used, in
this order:

| Provider  | Key variable         | Model variable      | Default model          |
|-----------|----------------------|---------------------|------------------------|
| Anthropic | `ANTHROPIC_API_KEY`  | `ANTHROPIC_MODEL`   | `claude-sonnet-5`      |
| OpenAI    | `OPENAI_API_KEY`     | `OPENAI_MODEL`      | `gpt-5-mini`           |
| Mistral   | `MISTRAL_API_KEY`    | `MISTRAL_MODEL`     | `mistral-large-latest` |

Override the model for any provider with the corresponding `*_MODEL` variable.

## Usage

```
ffhfind <question>     Ask a question; the answer opens in your browser.
ffhfind hist           Show the 10 most recent queries.
ffhfind hist <text>    Show past queries whose question contains <text>.
ffhfind run <id>       Re-run the SQL stored under history entry <id>.
ffhfind help           Show usage.
```

### Examples

```
ffhfind "which sites did I visit most often this month"
ffhfind "list pages I bookmarked but never visited"
ffhfind hist github
ffhfind run 42
```
