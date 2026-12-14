{inputs, ...}: {
  perSystem = {system, ...}: {
    _module.args.goFor = p:
      if inputs.devtools.packages ? ${system}
      then inputs.devtools.packages.${system}.go
      else (inputs.devtools.overlays.default p p).go;
  };
}
