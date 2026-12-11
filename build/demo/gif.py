"""Turns the recorded frames into docs/assets/demo.gif.

Each frame gets a palette of its own (octree, no dithering): the app's
colours stay true, the green and blue accents included, and the text stays
sharp. Frames that repeat the one before only store what changed.
"""

import json
import sys

from PIL import Image

frames_dir, out = sys.argv[1], sys.argv[2]
frames = json.load(open(f"{frames_dir}/frames.json"))
coded = []
for f in frames:
    im = Image.open(f"{frames_dir}/{f['file']}").convert("RGB")
    palette = im.quantize(colors=256, method=Image.Quantize.FASTOCTREE)
    coded.append(im.quantize(palette=palette, dither=Image.Dither.NONE))
coded[0].save(out, save_all=True, append_images=coded[1:], duration=[f["ms"] for f in frames], loop=0, disposal=1, optimize=False)
print(f"{out}: {len(coded)} frames, {sum(f['ms'] for f in frames) / 1000:.1f} s")
