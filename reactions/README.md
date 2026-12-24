The basic set of the reactions: `reaction-<name>.webp`, the animation, and
`reaction-<name>.thumb.webp`, a frame of it, for who doesn't want the animations. They are the
[Noto Animated Emoji](https://googlefonts.github.io/noto-emoji-animation/) of Google, licensed
under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/), scaled down to 96 pixels.

The names are the ones that `db/migrations/013_reactions.sql` of nerdz-api puts in
`reaction_images`: a new one goes in both. The caches keep a file for a year: a new drawing needs
a new name.
