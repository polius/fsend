class Fsend < Formula
  desc "Peer-to-peer, end-to-end encrypted file transfer"
  homepage "https://github.com/polius/fsend"
  url "https://github.com/polius/fsend/archive/refs/tags/v1.18.0.tar.gz"
  sha256 "bc1c1c9532c8f47a0851c5018fbe9ff9ab17b4738645fd2dff10c4643dea05bb"
  license "MIT"
  head "https://github.com/polius/fsend.git", branch: "main"

  depends_on "go" => :build

  # Module downloads happen in #fetch, which has network access; the build
  # and the test then run offline against the populated module cache.
  deny_network_access!

  def fetch
    system "go", "mod", "download"
  end

  def install
    # The release binaries are pure Go (goreleaser builds with
    # CGO_ENABLED=0); keep the bottles behaving the same.
    ENV["CGO_ENABLED"] = "0"

    # The "brew" build tag compiles out self-update and uninstall: brew
    # owns the binary and its version.
    ldflags = "-X github.com/polius/fsend/internal/version.Version=#{version}"
    system "go", "build", *std_go_args(ldflags: ldflags, tags: ["brew"]), "./cmd/fsend"

    # The man pages come from a second, tagged build: the generator needs
    # cobra/doc, which must stay out of the shipped binary.
    system "go", "build", "-tags", "fsend_man", "-o", "fsend-man", "./cmd/fsend"
    system "./fsend-man", "__man", man1

    generate_completions_from_executable(bin/"fsend", shell_parameter_format: :cobra)
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/fsend --version")

    # Self-update must be disabled: brew owns the binary. E039, exit 39.
    assert_match "brew upgrade fsend", shell_output("#{bin}/fsend --update 2>&1", 39)
  end
end
