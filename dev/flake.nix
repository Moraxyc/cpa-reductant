{
  description = "Development inputs for cpa-reductant";

  inputs = {
    treefmt-nix.url = "github:numtide/treefmt-nix";
    cliproxyapi = {
      url = "github:router-for-me/CLIProxyAPI/v8.1.11";
      flake = false;
    };
  };

  outputs = _: { };
}
