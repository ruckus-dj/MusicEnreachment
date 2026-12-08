import { render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import { IncomingGroupsPanel } from "./IncomingGroupsPanel";

it.each([
  ["en", 1, "1 group · source queue"],
  ["en", 2, "2 groups · source queue"],
  ["ru", 2, "Группы: 2 · очередь источников"],
  ["ru", 5, "Групп: 5 · очередь источников"],
] as const)("localizes the group count for %s (%i)", (locale, count, text) => {
  render(
    <IncomingGroupsPanel locale={locale} count={count}>
      <div />
    </IncomingGroupsPanel>,
  );
  expect(screen.getByText(text)).toBeVisible();
});
