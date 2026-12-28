"use strict";
const fs = require("node:fs");
const acorn = require("acorn");

// Legacy Mesquite rejects function declarations outside script and function bodies.
// Modern parsers can accept them even when targeting ES5.
function check(node, parent, grandparent, file) {
  if (node.type === "FunctionDeclaration" && parent.type !== "Program" &&
      !(parent.type === "BlockStatement" && grandparent.body === parent &&
        /^Function(Declaration|Expression)$/.test(grandparent.type))) {
    throw new SyntaxError(file + ":" + node.loc.start.line +
      " block function " + node.id.name + " is incompatible with legacy Mesquite");
  }
  for (const value of Object.values(node)) {
    if (Array.isArray(value)) {
      for (const child of value) if (child) check(child, node, parent, file);
    } else if (value && value.type) {
      check(value, node, parent, file);
    }
  }
}

for (const file of ["ui/session.js", "ui/app.js"]) {
  const script = acorn.parse(fs.readFileSync(file, "utf8"), {ecmaVersion: 5, locations: true});
  check(script, null, null, file);
  console.log(file + " passes Mesquite syntax checks");
}
