# Changelog

## Not released yet

- **The passage of each sentence, with slow models too:** the sentences are asked in groups,
  sized on the speed of the model, and each group is kept as it arrives. Before, a model that
  needed more than 4 minutes lost them all; now the limit is 8, and what was checked stays, also
  after a Stop. The notes say how many sentences were not checked and why, also when there was
  no more room in the conversation or the answer has more than 100. In the API `checks.quotes`
  can be `partial`, and `checks.sentences_unchecked` counts them.

## 0.4.4 (13 December 2026)

- **API for other programs** (`/api/v1/research`, [guide](guide/api.md)): a program starts a
  research, goes away and comes back for the answer, with the notes apart and Vedetta's checks
  as data: the pages read with their dates, the pages that did not open, the state of each
  link, the numbers and names not found. The API's researches run one at a time (up to 10
  wait), while those of the page never wait. If the model does not answer, the program knows at
  once. On the page they have their own list, "API searches", under the Library, and they stay
  out of Recent and of the Library. Each request has its own `request_id`, which finds it again
  whatever else was asked in the conversation; the page and the API do not ask in the same
  conversation at once, and deleting a conversation forgets its requests too.
- **A research that ends without an answer stays in the conversation**, with its question and
  how it ended (failed, with why, or stopped), on the page and in the API, and the next question
  keeps its own number. The model does not get it: it takes none of the earlier turns it sees.
  The answer is saved before Vedetta says it is done; if the archive refuses it, the page says
  so and the API gives it from memory (`error.code` `not_saved`). If the archive cannot even
  create the conversation of a new question, the page says so at once, and the research goes on
  with its answer on the screen only.
- **A page taken out because the conversation grew too long** no longer counts as read
  anywhere: not when the search is reopened, not in the follow-up questions, not in the API.
  The addresses written only in it no longer count as seen by the model.
- **Follow-up questions** count, of each page read before, only the text the model had: not
  the rest of a page too long to fit, nor a copy of the page read again since. The page stays
  on the list the model gets, and it can open it again.
- **A page larger than 4 MB** is no longer cut without a word: the model is told it has only
  the first part, and the notes say how many pages were cut so.
- **The note on the backup search service** says why it was used: when the main service found
  nothing, it no longer says the main service "did not always answer".
- **Names sent back:** when a page the model read writes a name almost the same ("Besidotech",
  where the decree read writes BESIDETECH), the model is shown that spelling with the name, so
  it can correct a misspelling. Translations stay as they are.
- **Settings → Appearance:** the phrase above the search box can be hidden ("Phrase above the
  box": Show / Hide), saved in the browser like the theme.
- **degoog as a search service**, next to SearXNG: its own row in Settings → Services
  (`DEGOOG_URL` in `.env`), found by the first run at the usual addresses. Vedetta tells it the
  language of each search, knows which engine found each result and names the engines that
  did not answer. Given a degoog address, the SearXNG row says to move it to the degoog one.

## 0.4.3 (26 November 2026)

- **Settings → Access:** "Remove" no longer empties "Current code" while you type it, so an
  access code set from the page can be removed again.
- **Installation guide:** with Podman, the two lines to run once also keep Vedetta running
  after you log out (on a machine reached with ssh it stopped 10 seconds later). Clearer
  words on a missing value in `.env`, on changing from essential to core, and on removing
  everything.

## 0.4.2 (25 November 2026)

The first public version. We have the answer; the question is up to you.

- **Research:** the model searches, opens pages, reads them whole and goes on as long as it
  needs, up to 40 searches and readings. You see each step and can stop it.
- **Checks before the answer:** numbers and names, details seen only in a preview, cited pages
  the model did not read, work the answer says it did, addresses that came from nowhere.
- **After the answer:** for each sentence, the passage of the page that says it, when there is one.
- **Follow-up questions**, with the pages already read.
- **Models:** any OpenAI-compatible service, at home or in the cloud.
- **Search:** SearXNG, Brave, Tavily, Serper, Exa. **Pages and PDFs:** built-in reader, Jina
  Reader, a browser you already have, Firecrawl, Exa.
- **Interface** in English and Italian, on the phone too; copy and print of an answer; the first
  run looks for the services you have.
- **Your data:** everything on your computer, an access code if you want one, a button to delete.
- **Two packages:** only Vedetta, or Vedetta with SearXNG and Jina Reader.

### Known problems

- A page that asks to log in can be counted as read.
- Vedetta may open a page to check one detail and not show the model the rest of it.
- "7 million and a half" is read as 7 million, and the number can be marked as not found.
- A number with more than 16 digits is compared, and shown, rounded.

What we measured, and what we did not, is in [Measurements](guide/measurements.md).
