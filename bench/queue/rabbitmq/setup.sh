#!/bin/sh
# Copyright (c) 2026 The liustack/sqlite Authors.
# SPDX-License-Identifier: MIT
# Use of this source code is governed by the MIT license in LICENSE at the
# root of this repository.

# setup.sh WORKDIR: downloads Erlang and RabbitMQ into WORKDIR on
# linux/amd64. Nothing is installed on the machine: the broker runs from the
# directory, and deleting the directory removes it.
set -eu
W=$(mkdir -p "$1" && cd "$1" && pwd)
mkdir -p "$W/dl" "$W/otp" "$W/tmp"
cd "$W/dl"
curl -fsSL -o otp.tar.gz https://builds.hex.pm/builds/otp/ubuntu-24.04/OTP-27.3.4.20.tar.gz
curl -fsSL -o rmq.tar.xz https://github.com/rabbitmq/rabbitmq-server/releases/download/v4.4.1/rabbitmq-server-generic-unix-4.4.1.tar.xz
sha256sum -c - <<SUMS
6402f6d51b5f5d0fdde74678c47f32a67b83ccae7268770c867f3aa41edd9ba5  otp.tar.gz
667c652c1cb272c02f8a25b1ef32e981661f358b399a9d5c227982cc2101390f  rmq.tar.xz
SUMS
tar -xzf otp.tar.gz -C "$W/otp" --strip-components=1
(cd "$W/otp" && ./Install -minimal "$W/otp" >/dev/null)
tar -xJf rmq.tar.xz -C "$W"
"$W/otp/bin/erl" -noshell -eval 'io:format("otp ~s~n", [erlang:system_info(otp_release)]), halt().'
