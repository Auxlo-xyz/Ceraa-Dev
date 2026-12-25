# deployment-mini-environments

One subdirectory per place Ceraa can run, each carrying the complete source
needed to stand Ceraa up on that host from scratch.

`railway/` holds the Railway recipe. The Ceraa binary itself is not stored
here: deployments fetch the prebuilt, packed binary from the
EmperorMK/Ceraa-Dev GitHub release assets
(`https://github.com/EmperorMK/Ceraa-Dev/releases/download/vX.Y.Z/ceraa-linux-amd64.upx`),
so a ship only has to move the version tag in the download URL.
