/** Capture live inputs for a data or lifecycle hook owned by a portable outlet. */
export function bindIncomingHook<Props, Model>(
  useController: (props: Props) => Model,
  props: Props,
): () => Model {
  return function useBoundController() {
    return useController(props);
  };
}
