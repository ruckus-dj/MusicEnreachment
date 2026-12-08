import { type ComponentProps, useState } from "react";
import { SourceInspectorView } from "./SourceInspectorView";
import {
  SourceListPageView,
  type SourceListPageViewProps,
} from "./SourceListPageView";
import { MissingSourceView } from "./SourcePageFeedbackView";
import {
  SourceRootDetailView,
  type SourceRootDetailViewProps,
} from "./SourceRootDetailView";
import { renderSourceError, type SourceError } from "./sourceError";
import type { SourceInspectorViewProps } from "./sourceInspectorModel";
import type { SourceWriteNotice } from "./sourceRootCommands";
import {
  type SourcesRoute,
  sourceDetailHref,
  sourceLocationHref,
  sourcesHref,
} from "./sourcesRoute";

type MissingSourceViewProps = ComponentProps<typeof MissingSourceView>;

/**
 * Data for the fixed list, root, and location pages.
 */
export type SourcesPage<I extends object = Record<never, never>> =
  | ({ view: "list" } & SourceListPageViewProps)
  | ({ view: "detail"; detail: "root" } & SourceRootDetailViewProps<I>)
  | ({ view: "detail"; detail: "missing" } & MissingSourceViewProps)
  | ({ view: "location" } & SourceInspectorViewProps);

export type SourcesReaders = {
  useList: () => SourcesPage;
  useRoot: (id: string) => SourcesPage;
  useLocation: (id: string, locationId: string) => SourcesPage;
};

type Feedback = {
  notice?: SourceWriteNotice | SourceError;
  onNotice: (notice?: SourceWriteNotice | SourceError) => void;
};

/** Mount only the addressed reader, with write feedback shared across pages. */
export function SourcesContent({
  route,
  useReaders,
}: {
  route: SourcesRoute;
  useReaders: () => SourcesReaders;
}) {
  const { useList, useRoot, useLocation } = useReaders();
  const [notice, onNotice] = useState<Feedback["notice"]>();
  const feedback = { notice, onNotice };
  switch (route.view) {
    case "list":
      return (
        <ReadSourcePage key={sourcesHref} usePage={useList} {...feedback} />
      );
    case "detail":
      return (
        <ReadSourcePage
          key={sourceDetailHref(route.id)}
          usePage={useRoot.bind(null, route.id)}
          {...feedback}
        />
      );
    case "location":
      return (
        <ReadSourcePage
          key={sourceLocationHref(route.id, route.locationId)}
          usePage={useLocation.bind(null, route.id, route.locationId)}
          {...feedback}
        />
      );
  }
}

function ReadSourcePage({
  usePage,
  notice,
  onNotice,
}: Feedback & { usePage: () => SourcesPage }) {
  const page = usePage();
  const message =
    notice && "locale" in page
      ? "type" in notice
        ? renderSourceError(notice, page.locale)
        : notice[page.locale]
      : undefined;

  switch (page.view) {
    case "list":
      return (
        <SourceListPageView
          {...page}
          notice={message}
          onRegistered={onNotice}
        />
      );
    case "detail":
      return page.detail === "root" ? (
        <SourceRootDetailView
          key={page.removal?.snapshot.id}
          {...page}
          notice={message}
          onNotice={onNotice}
        />
      ) : (
        <MissingSourceView {...page} />
      );
    case "location":
      return <SourceInspectorView {...page} />;
  }
}
