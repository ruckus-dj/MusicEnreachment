import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";

import * as client from "../frontend/src/api/generated/client.schemas.ts";
import {
  canonicalCatalog,
  prototypeCatalog,
  renderCatalog,
} from "./generate-delivery-diagnostic-catalog.mjs";

const canonical = readFileSync(canonicalCatalog);
const catalog = JSON.parse(canonical);
const { schemas } = JSON.parse(
  readFileSync(new URL("../frontend/openapi.json", import.meta.url)),
).components;

test("the prototype carries the identical diagnostic catalog", () => {
  assert.deepEqual(readFileSync(prototypeCatalog), canonical);
});

test("the generator rejects a reason that is not safe as a SQL literal", () => {
  assert.throws(() => renderCatalog({
    ...catalog,
    reasons: { ...catalog.reasons, "'": { en: "English", ru: "Русский" } },
  }), /safe codes/);
});

test("delivery reasons in OpenAPI and client schemas match the canonical catalog", () => {
  const expectedReasons = Object.keys(catalog.reasons).sort();
  for (const [name, field, suffix] of [
    ["DeliveryFailureCause", "reason", "Reason"],
    ...[
      "OperationResponse",
      "OperationsPipelineScheduledRetry",
      "OperationsPipelineDeliveryFailure",
      "OperationsPipelineStageRetry",
      "ProviderFailureDiagnostic",
    ].map((name) => [name, "delivery_reason", "DeliveryReason"]),
  ]) {
    assert.deepEqual([...schemas[name].properties[field].enum].sort(), expectedReasons, `${name} OpenAPI reasons`);
    assert.deepEqual(Object.values(client[`${name}${suffix}`]).sort(), expectedReasons, `${name} client reasons`);
  }
});

test("current operations and both detached delivery schemas validate diagnostic detail", () => {
  const { wireKey, minimum, maximum } = catalog.parameters.httpStatus;
  for (const name of ["OperationResponse", "OperationsPipelineScheduledRetry", "OperationsPipelineDeliveryFailure"]) {
    const { properties: fields, required } = schemas[name];
    assert.equal(required.includes("delivery_reason"), name !== "OperationResponse");
    assert.equal(required.includes(wireKey), false);
    assert.equal(required.includes("delivery_diagnostic"), false);
    assert.equal(fields.delivery_diagnostic.$ref, "#/components/schemas/DeliveryDiagnostic");
    assert.equal(fields[wireKey].type, "integer");
    assert.equal(fields[wireKey].minimum, minimum, `${name} minimum HTTP status`);
    assert.equal(fields[wireKey].maximum, maximum, `${name} maximum HTTP status`);
  }
});

test("the public diagnostic detail matches the canonical enumerations, bounds, and patterns", () => {
  const { reference, parameters } = catalog;
  const { osCode, sqlState, action, stage, databaseAction } = parameters;
  const schema = schemas.DeliveryDiagnostic;
  const fields = schema.properties;
  for (const [wireKey, modelField, parameter] of [
    ["action", "Action", action],
    ["stage", "Stage", stage],
    ["database_action", "DatabaseAction", databaseAction],
  ]) {
    const expected = [...parameter.values].sort();
    assert.deepEqual([...fields[wireKey].enum].sort(), expected, `${wireKey} OpenAPI values`);
    assert.deepEqual(Object.values(client[`DeliveryDiagnostic${modelField}`]).sort(), expected, `${wireKey} client values`);
  }
  assert.equal(fields.os_code.minimum, osCode.minimum);
  assert.equal(fields.os_code.maximum, osCode.maximum);
  assert.equal(fields.sqlstate.pattern, sqlState.pattern);
  assert.equal(fields[reference.wireKey].pattern, reference.pattern);
  assert.deepEqual(schema.required, [reference.wireKey]);
});

test("the public duration pair is optional and bounded on both diagnostic causes", () => {
  const { durationMs, durationBasis } = catalog.parameters;
  for (const name of ["DeliveryDiagnostic", "DeliveryFailureCause"]) {
    const { properties, required = [] } = schemas[name];
    assert.equal(required.includes("duration_ms"), false);
    assert.equal(required.includes("duration_basis"), false);
    assert.equal(properties.duration_ms.type, "integer");
    assert.equal(properties.duration_ms.minimum, durationMs.minimum);
    assert.equal(properties.duration_ms.maximum, durationMs.maximum);
    assert.deepEqual(properties.duration_basis.enum, durationBasis.values);
    assert.deepEqual(Object.values(client[`${name}DurationBasis`]), durationBasis.values);
  }
});
