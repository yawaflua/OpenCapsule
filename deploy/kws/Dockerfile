# Build the static aarch64-musl Marusia wakeword helper with the original
# TFLite model runtime. TensorFlow is pinned; the resulting binary is static.
FROM ghcr.io/cross-rs/aarch64-unknown-linux-musl:0.2.5 AS build
ARG TF_VERSION=v2.16.1
RUN mkdir -p /src && \
    curl -fsSL "https://github.com/tensorflow/tensorflow/archive/refs/tags/${TF_VERSION}.tar.gz" \
    | tar -xz -C /src && mv /src/tensorflow-* /src/tf
COPY CMakeLists.txt toolchain-aarch64-musl.cmake /src/kws/
# CMake needs the source path to exist at configure time; the real file is
# copied after the expensive TFLite build so helper edits rebuild in seconds.
RUN touch /src/kws/kws.cc
RUN cmake -S /src/kws -B /src/build -DCMAKE_BUILD_TYPE=Release \
        -DCMAKE_TOOLCHAIN_FILE=/src/kws/toolchain-aarch64-musl.cmake \
        -DTF_SRC=/src/tf -DKWS_SRC=/src/kws && \
    cmake --build /src/build --target tensorflow-lite -j"$(nproc)"
COPY kws.cc /src/kws/
RUN cmake --build /src/build --target kws -j"$(nproc)"

FROM scratch
COPY --from=build /src/build/kws /kws
CMD ["/kws"]
