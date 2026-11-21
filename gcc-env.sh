# Portable gcc-14 for cgo builds, extracted from Debian trixie debs into /tmp/gccroot.
export PATH=/tmp/gccroot/usr/bin:/tmp/gccroot/usr/x86_64-linux-gnu/bin:$PATH
export LD_LIBRARY_PATH=/tmp/gccroot/usr/lib/x86_64-linux-gnu:/tmp/gccroot/usr/lib/gcc/x86_64-linux-gnu/14${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}:/workspace/development/ceraa/bin
export LIBRARY_PATH=/tmp/gccroot/usr/lib/x86_64-linux-gnu:/tmp/gccroot/usr/lib/gcc/x86_64-linux-gnu/14
export CPATH=/tmp/gccroot/usr/include/x86_64-linux-gnu:/tmp/gccroot/usr/include
export CC=gcc-14
export CERAA_FAZE_SO=/workspace/development/ceraa/bin/libfaze_cdylib.so
# The linker resolves libc_nonshared.a by absolute host path without this;
# the sysroot keeps the link inside the portable tree.
export CGO_CFLAGS="--sysroot=/tmp/gccroot"
export CGO_LDFLAGS="--sysroot=/tmp/gccroot"
