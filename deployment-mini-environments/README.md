# deployment-mini-environments

One subdirectory per place Ceraa can run, each carrying the complete source
needed to stand Ceraa up on that host from scratch.

`railway/` holds the Railway recipe. The Ceraa binary itself is not stored
here: deployments fetch the prebuilt, packed binary from the public auxloxyz
dist branch (`dist-vX.Y.Z`), which must be refreshed on every ship.
