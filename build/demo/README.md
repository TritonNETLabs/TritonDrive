# The demo GIF

`docs/assets/demo.gif`, shown in the top-level README, is recorded from
this checkout:

```bash
sh build/demo/run.sh                   # the sidebar shows the latest tag's version
VERSION=0.2.0 sh build/demo/run.sh     # or the one you give
```

It needs Docker with `/dev/fuse` (Docker Desktop has it), and takes a few
minutes. Re-record it when the web app changes how it looks.

What it does:

1. Builds the image with Samba and starts a throwaway node,
   `http://nas.local:8080`, on a network of its own, with no ports
   published. Its three accounts are folders on tmpfs.
2. `setup.py` fills it through the API: an administrator with a random
   password, a pool, three volumes, two share users, shares, pictures it
   draws itself, documents, backups and public links. Nothing in it is
   real.
3. `record.mjs` walks the web app with Playwright at 1280×800 and saves a
   screenshot for each moment, with how long it shows.
4. `gif.py` makes the GIF, with a palette for each frame. The pictures
   are flat on purpose: smooth skies band in a GIF.
5. Everything it started is removed: containers, the network and volumes.

To change what the GIF shows, edit the scenes in `record.mjs`.
