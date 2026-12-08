# plex-plugin-mediux

Automatic [Mediux](https://mediux.io) artwork for Plex: movie and show posters,
backgrounds, logos, season posters and episode title cards, chosen by your
preferred Mediux creators.

It runs as a custom Plex metadata provider (Plex Media Server 1.43 or newer).
Plex Movie and Plex Series stay in charge of matching, titles, summaries and
watch history; this provider only supplies the artwork. Anything Mediux has no
artwork for keeps Plex's normal artwork.

**Status: early testing.** See [PLAN.md](PLAN.md) for the design and what has
been tested so far.

## Install

1. **Run the container.** Use [docker-compose.yml](docker-compose.yml) as is,
   for example as a new stack in Dockhand or Portainer. It publishes port
   `38600` and keeps its settings in `/mnt/cache/appdata/plex-plugin-mediux`
   (change the left side of the volume to your own appdata location).
2. **Open the settings page** at `http://<server-ip>:38600`. Choose your
   creators and artwork options, then save. Mediux's API needs no key, and
   nothing is configured through environment variables or files.
3. **Add the providers in Plex:** Settings → Metadata Agents → Add Provider,
   once with `http://<server-ip>:38600/movies` and once with
   `http://<server-ip>:38600/tv`.
4. **Create an agent for each:** pick **Plex Movie** (or **Plex Series**) as
   the Primary, add **Mediux Artwork**, and drag it to the top so its artwork
   wins. The Primary cannot be changed after the agent is created.
5. **Use the agent** for a library (library → Edit → Advanced → Agent) and
   refresh. Try it on a small test library first.

Plex reads the movie or show ID from TMDB/TVDB tags in file names, such as
`{tmdb-291870}` from Radarr or Sonarr naming. Without a tag it falls back to
an exact title and year match.

Plex downloads each image through the container by default (Settings →
Artwork rules → Images → Delivery). That way an image a creator replaces on Mediux reaches
Plex too: Mediux's own image addresses never change, so Plex would keep the
old copy.

**Opening the settings page from outside your home network:** put it behind a
reverse proxy that asks for a login (Pangolin, Authelia, Cloudflare Access and
so on). The page holds your Plex server tokens, so don't expose it without one. Plex
keeps using the local `http://<server-ip>:38600/...` addresses either way.

## What else it does

The settings page has a **Dashboard**, your **Library**, **Collections**,
**Saved picks**, **Activity** and **Settings**, with a search box that finds
any title in your Plex or on Mediux.

- **Pick sets yourself.** Open any title to see every Mediux set for it, with
  its creator, when it was last updated and a row of its images. **Use this
  set** lets you take only some parts of it (poster, background, season
  posters, title cards), so each part can come from a different set. Your pick
  wins over AURA and creator priority. Plex refreshes the title right away
  (turn that off to save the pick only), and an option also replaces artwork
  that is locked in Plex.
- **Collection art.** The **Collections** page lists your Plex movie
  collections that Mediux has art for, matched by name ("The Matrix
  Collection"). Using a set sends the collection's own poster and background
  to Plex, and can also make the set your pick for every movie in it,
  including ones you add later. Collections Kometa builds by genre or list
  aren't on Mediux and are left out.
- **New sets for your titles.** The Dashboard lists sets created or changed on
  Mediux in the last week for titles in your Plex.
- **AURA picks.** If you choose sets in [AURA](https://github.com/mediux-team/AURA),
  share AURA's data folder with the container (the commented line in the
  compose file) and the provider uses your saved sets ahead of creator
  priority (but after picks made on this page), on every Plex server. It
  only reads AURA's database. Keep picking in AURA, here, or both: titles you
  haven't picked in AURA get their art from this provider. To leave out one of
  AURA's picks without going back to AURA, open the title and choose
  **Ignore AURA's pick**; if you later change that pick in AURA, the new one
  applies.
- **Watch for new artwork.** Plex only asks for artwork when a title is added
  or refreshed. The provider re-checks Mediux on a schedule for titles Plex has
  asked about. When something new appears, such as a title card uploaded after
  the episode aired, it asks your Plex servers to refresh that title and can
  post to a Discord channel. Under **Settings → Plex servers**, use **Sign in
  with Plex** to add your servers (the provider finds an address it can
  reach and keeps the tokens to itself); the Discord webhook goes under
  **Settings → Watch & notify**.
- **Try your rules** (Settings → Artwork rules) shows what your settings pick
  for any title, and **Activity** lists what Plex asked for and what happened.

Posters you uploaded or locked in Plex, for example through AURA or Kometa, are
never replaced.

## Updating

The settings page footer says when a newer version is published. Containers
deployed as a stack (Dockhand, Portainer, Compose) don't show up in Unraid's
own update check. To update:

```bash
docker pull ghcr.io/jjbobzin/plex-plugin-mediux:latest
```

Then recreate the stack (in Dockhand: a full recreate, not just a restart).
The footer then shows the new version. Your settings are kept.

## Credits

Artwork selection is adapted from
[Pukabyte's Mediux plugin for Silo](https://github.com/Pukabyte/silo-plugin-mediux).
Not affiliated with Mediux or Plex.

## License

[AGPL-3.0-or-later](LICENSE).
