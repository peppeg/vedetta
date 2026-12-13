# API

Other programs can use Vedetta too. A program starts a research, goes away, and comes back
for the answer, with Vedetta's checks as data: the pages read and their dates, the links, the
numbers and names not found.

The addresses start with `/api/v1/`. Within version 1 fields can be added. None is removed,
and none changes meaning. Other addresses under `/api/` belong to Vedetta's page and can
change.

## Access

The API has the same access as the page. Without an access code, whoever reaches Vedetta can
use it. With a code, send it with each request:

```
Authorization: Bearer <code>
```

or `X-Vedetta-Token: <code>`. If a program on another machine uses Vedetta, set an access
code (see [Security](security.md)). From a browser, other sites cannot call Vedetta unless
you list them (`VEDETTA_CORS_ORIGINS`).

## Start a research

```
POST /api/v1/research
Content-Type: application/json

{ "question": "Who was Philipp Emanuel Weidmann?", "language": "en" }
```

- `question` is required.
- `language` is the language of the answer and of the notes: `it`, `en`, `de`, `fr` or `es`.
  Leave it out and Vedetta reads it from the question. A very short question ("Who is X?") may
  not show its language, and then it is English. A program that knows the language should
  send it.
- `follow_up_of` is the `id` of a research, to ask a follow-up in the same conversation.
  The `id` stays the same and `turn` grows.

The model, the search service and the page reader are the ones chosen in Settings. A field
this version does not know is refused with 400. It is never silently ignored.

The answer comes at once:

```
202 Accepted
Location: /api/v1/research/9aa18e52-…

{ "id": "9aa18e52-…", "turn": 1, "status": "running" }
```

`status` is `queued` when other researches are ahead, and then `queue_position` says where
this one is.

| Code | `error.code` | When |
|---|---|---|
| 400 | `invalid_request`, `question_required`, `language_unsupported` | the request is not right |
| 401 | `access_code_required` | an access code is set and was not sent |
| 404 | `not_found` | `follow_up_of` names no research |
| 409 | `busy` | a research is running or waiting in that conversation |
| 429 | `queue_full` | 10 researches are waiting already; `Retry-After` says when to try again |
| 503 | `model_unreachable` | the model did not give its list of models within 5 seconds: nothing was started |

Errors always have the same shape:

```json
{ "error": { "code": "model_unreachable", "message": "the model does not answer: …" } }
```

## One at a time

The API's researches run one at a time, in the order they came. There is one model, and two
researches at once slow each other down. Up to 10 can wait.

Searches started from the page never wait in this queue: they start at once, even while a
research of the API is running.

The queue is kept in memory. If Vedetta restarts, researches that were waiting or running
become `interrupted`: start them again.

## Read a research

```
GET /api/v1/research/{id}
GET /api/v1/research/{id}?turn=2
```

Without `turn` you get the last question of the conversation.

| `status` | What it means |
|---|---|
| `queued` | waiting; `queue_position` says where |
| `running` | at work; `progress` says the phase (`starting`, `searching`, `reading`, `writing`, `checking`), the searches made and the pages asked for (`reads`; some may not open) |
| `done` | finished: `result` has the answer. If the archive could not save it, `error.code` is `not_saved`: the answer is kept in memory for 24 hours, until Vedetta restarts |
| `stopped` | stopped on request; `result` has what was written, or is `null` |
| `failed` | finished without an answer; `error` says why |
| `interrupted` | asked and never answered, and nobody is working on it: Vedetta was restarted |

There is no percentage. How much work is left is decided by the model as it works, so a
percentage would be invented. A research takes minutes, so reading the status every 15–30
seconds is enough.

A question that ends without an answer, failed or stopped, keeps its turn: the conversation
saves it with how it ended, and the page shows it too.

The other fields of a research: `turn`, `turns` (turns saved in the conversation),
`question`, `origin` (`api`, or `page` for a search started from the page), `created_at`,
`started_at`, `finished_at`.

### The result

| Field | What it holds |
|---|---|
| `answer` | the answer, in Markdown, without the notes |
| `notes` | Vedetta's notes in Markdown, as the page shows them: what was done, what to check, the pages read |
| `language`, `model` | the language the answer was asked in (the notes are in it), and the model that wrote it |
| `provenance` | `researched` (the answer cites pages the model read), `parametric` (it cites none: it rests on previews and on what the model knows), `partial`, `degraded` (the model failed at some step) |
| `partial` | the research was cut short (a stop, a limit): the answer may be incomplete |
| `pages_read` | the pages the model read, in order: `n` (its number in the notes), `url`, `title`, `published` and `modified` (the dates the page declares, as `YYYY-MM-DD`; absent when it declares none), `file_date` (the dates are a PDF file's, not always the document's), `partial` (only a part was read), `read_at`, `from_memory` (Vedetta's copy of the page, read earlier) |
| `pages_removed` | pages read and then taken out, because the conversation grew too long |
| `pages_unreadable` | pages the model asked for that did not open: `url`, `reason` |
| `links` | each link of the answer, once, with its `state` (below) |
| `checks` | the checks: `quotes` (`done`, or why there are no quotes), `sentences` and `sentences_quoted` (sentences asked for a quote, and those whose quote was found on a page read), `numbers_checked`, `numbers_missing` (`sentence`, `numbers` found nowhere the model saw), `names_missing` (names added after the review and found nowhere: `sentence`, `names`, `near`, spellings close to each name seen in the sources), `sent_back` (sentences the review sent back to the model) |
| `search` | `queries`, `empty`, `engines_silent` (engines that did not answer), `fallback` (some searches went to the backup service) and `fallback_why` (`failed`: the main service did not answer; `empty`: it found nothing; `both`) |
| `details` | `not_saved` for an answer saved before December 2026: pages, links and language were not kept as data then |

The states of a link:

- `read`: the model read the page in this research;
- `checked`: the model did not read it; Vedetta opened it, and it says what the sentences
  citing it say;
- `partial`: it says it only in part;
- `unread`: not read and not checked;
- `address`: the link only gives an address, such as a project's site, and cites nothing.

There is no verdict and no score. Vedetta gives what it checked, and the program decides how
much weight to give it.

## Stop, delete, follow

- `POST /api/v1/research/{id}/stop` stops a research. One that is running saves what it has
  (`202`, `"status": "stopping"`). One that is waiting leaves the queue (`200`,
  `"status": "stopped"`). `409 not_running` if it is over.
- `DELETE /api/v1/research/{id}` deletes the conversation with all its turns, like Delete
  on the page.
- `GET /api/v1/research/{id}/events?from=N` gives the events of a running research as the
  page gets them (Server-Sent Events). These events belong to the page and can change
  between versions. A program should rely on the status.

## On the page

The API's researches have a page of their own, **API searches**, under the Library in the
menu. It appears once there is one. They are not in Recent or in the Library, so a program
that asks often does not crowd them. You can find them, read them, continue them and delete
them from there, as in the Library, and what Vedetta keeps (see [Your data](your-data.md))
applies to them too. A research of the API continued from the page stays on that page.

## Examples

With `curl`:

```
curl -s -X POST http://localhost:3030/api/v1/research \
  -H 'Content-Type: application/json' \
  -d '{"question": "Who was Philipp Emanuel Weidmann?"}'

curl -s http://localhost:3030/api/v1/research/<id>
```

In Python, with the standard library only:

```python
import json, time, urllib.request

BASE = "http://localhost:3030/api/v1"
CODE = None  # the access code, if one is set

def call(method, path, body=None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(BASE + path, data=data, method=method,
                                 headers={"Content-Type": "application/json"})
    if CODE:
        req.add_header("Authorization", "Bearer " + CODE)
    with urllib.request.urlopen(req) as r:  # 4xx and 5xx raise HTTPError, with the error in its body
        return json.load(r)

start = call("POST", "/research", {"question": "Who was Philipp Emanuel Weidmann?"})
while True:
    time.sleep(15)
    r = call("GET", f"/research/{start['id']}?turn={start['turn']}")
    if r["status"] not in ("queued", "running"):
        break

if r["result"]:
    print(r["result"]["answer"])
    for p in r["result"]["pages_read"]:
        print(p["n"], p["url"], p.get("published", ""))
else:
    print(r["status"], r["error"])
```

## Both sides of a claim

Vedetta does not judge claims. To weigh one, start two researches, one looking for what
supports it and one for what contradicts it, and compare the two answers and their checks.
