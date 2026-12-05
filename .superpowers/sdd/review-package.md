diff --git a/frontend/apps/user/src/pages/create/CreateStudioPage.tsx b/frontend/apps/user/src/pages/create/CreateStudioPage.tsx
index 6efcae6..4a1069c 100644
--- a/frontend/apps/user/src/pages/create/CreateStudioPage.tsx
+++ b/frontend/apps/user/src/pages/create/CreateStudioPage.tsx
@@ -73,20 +73,25 @@ const TEXT_MODELS = [
 ];
 
 const IMAGE_RATIOS = ['1:1', '3:2', '2:3', '4:3', '3:4', '5:4', '4:5', '16:9', '9:16', '21:9'] as const;
 const IMAGE_RESOLUTIONS = ['1K', '2K', '4K'] as const;
 const VIDEO_RATIOS = ['16:9', '9:16', '1:1'] as const;
 const VIDEO_DURATIONS = [6, 10] as const;
 const HISTORY_PAGE_SIZES = [20, 50, 100] as const;
 type HistoryDeleteScope = 'before_3d' | 'before_7d' | 'all';
 const TEXT_MAX_ATTACHMENTS = 5;
 const VIDEO_MAX_ATTACHMENTS = 7;
+
+type AttachmentItem =
+  | { type: 'data'; id: string; name: string; dataUrl: string }
+  | { type: 'url'; id: string; name: string; url: string; thumbUrl?: string };
+
 const SUGGESTIONS = [
   {
     title: '极简产品广告',
     image: '/examples/case-1.jpg',
     prompt: `A minimalist product advertisement with a {argument name="product" default="fried chicken bucket"} placed on a clean white podium.
 
 Background: soft gradient ({argument name="background gradient" default="light cream to white"}), clean studio.
 
 Lighting: soft diffused, premium Apple-style.
 
@@ -195,39 +200,47 @@ export default function CreateStudioPage() {
   const mode = modeFromPath(location.pathname);
   const [prompt, setPrompt] = useState('');
   const [textModel, setTextModel] = useState(TEXT_MODELS[0]!.code);
   const [imageModel, setImageModel] = useState(IMAGE_MODELS[0]!.code);
   const [videoModel, setVideoModel] = useState(VIDEO_MODELS[0]!.code);
   const [imageRatio, setImageRatio] = useState<(typeof IMAGE_RATIOS)[number]>('1:1');
   const [imageResolution, setImageResolution] = useState<(typeof IMAGE_RESOLUTIONS)[number]>('1K');
   const [videoRatio, setVideoRatio] = useState<(typeof VIDEO_RATIOS)[number]>('16:9');
   const [count, setCount] = useState(1);
   const [duration, setDuration] = useState<(typeof VIDEO_DURATIONS)[number]>(6);
-  const [attachments, setAttachments] = useState<Array<{ id: string; name: string; dataUrl: string }>>([]);
+  const [attachments, setAttachments] = useState<AttachmentItem[]>([]);
   const [textResult, setTextResult] = useState('');
   const [task, setTask] = useState<GenerationTask | null>(null);
   const [historyPageSize, setHistoryPageSize] = useState<(typeof HISTORY_PAGE_SIZES)[number]>(20);
   const [preview, setPreview] = useState<{ url: string; type: 'image' | 'video'; title: string } | null>(null);
   const pollRef = useRef<number | null>(null);
   const promptRef = useRef<HTMLTextAreaElement | null>(null);
   const fileInputRef = useRef<HTMLInputElement | null>(null);
+  const reEditQueueRef = useRef<GenerationTask | null>(null);
 
   useEffect(() => () => {
     if (pollRef.current) window.clearInterval(pollRef.current);
   }, []);
 
   useEffect(() => {
     setTask(null);
     setTextResult('');
     setAttachments([]);
   }, [mode]);
 
+  useEffect(() => {
+    if (reEditQueueRef.current && mode === 'image') {
+      applyReEdit(reEditQueueRef.current);
+      reEditQueueRef.current = null;
+    }
+  }, [mode]);
+
   useEffect(() => {
     if (imageModels.length && !imageModels.some((m) => m.code === imageModel)) setImageModel(imageModels[0]!.code);
     if (textModels.length && !textModels.some((m) => m.code === textModel)) setTextModel(textModels[0]!.code);
     if (videoModels.length && !videoModels.some((m) => m.code === videoModel)) setVideoModel(videoModels[0]!.code);
   }, [imageModel, imageModels, textModel, textModels, videoModel, videoModels]);
 
   useEffect(() => {
     const el = promptRef.current;
     if (!el) return;
     el.style.height = 'auto';
@@ -251,36 +264,36 @@ export default function CreateStudioPage() {
     },
     onError: (e) => toast.error(e instanceof ApiError ? e.message : '删除失败'),
   });
 
   const createImage = useMutation({
     mutationFn: () => genApi.createImage({
       model: imageModel,
       prompt,
       count,
       ratio: imageRatio,
-      ref_assets: attachments.map((item) => item.dataUrl),
+      ref_assets: refAssets(),
       mode: attachments.length ? 'i2i' : 't2i',
       params: { resolution: imageResolution, quality: 'high' },
     }),
     onSuccess: (t) => handleTask(t),
     onError: (e) => toast.error(e instanceof ApiError ? e.message : '生成失败'),
   });
 
   const createVideo = useMutation({
-    mutationFn: () => genApi.createVideo({ model: videoModel, prompt, duration, ratio: videoRatio, quality: 'hd', ref_assets: attachments.map((item) => item.dataUrl), mode: attachments.length ? 'i2v' : 't2v' }),
+    mutationFn: () => genApi.createVideo({ model: videoModel, prompt, duration, ratio: videoRatio, quality: 'hd', ref_assets: refAssets(), mode: attachments.length ? 'i2v' : 't2v' }),
     onSuccess: (t) => handleTask(t),
     onError: (e) => toast.error(e instanceof ApiError ? e.message : '生成失败'),
   });
 
   const createText = useMutation({
-    mutationFn: () => genApi.createText({ model: textModel, prompt, max_tokens: 1600, images: attachments.map((item) => item.dataUrl) }),
+    mutationFn: () => genApi.createText({ model: textModel, prompt, max_tokens: 1600, images: refAssets() }),
     onSuccess: async (res) => {
       setTextResult(res.content || '');
       toast.success('文字生成完成');
       await refreshMe();
       qc.invalidateQueries({ queryKey: ['gen.history'] });
     },
     onError: (e) => toast.error(e instanceof ApiError ? e.message : '生成失败'),
   });
 
   const inProgress = task && (task.status === 0 || task.status === 1);
@@ -331,20 +344,41 @@ export default function CreateStudioPage() {
       toast.info('先描述你想创作的内容');
       return;
     }
     ensureLoggedIn(() => {
       if (mode === 'text') createText.mutate();
       else if (mode === 'video') createVideo.mutate();
       else createImage.mutate();
     }, '登录后即可开始创作');
   };
 
+  const applyReEdit = (item: GenerationTask) => {
+    const result = item.results?.[0];
+    if (!result?.url) return;
+    setPrompt(item.prompt || '');
+    setAttachments([
+      { type: 'url', id: `reedit-${item.task_id}`, name: '二次编辑', url: result.url, thumbUrl: result.thumb_url },
+    ]);
+    promptRef.current?.focus();
+  };
+
+  const handleReEdit = (item: GenerationTask) => {
+    if (mode !== 'image') {
+      reEditQueueRef.current = item;
+      navigate('/create/image');
+      return;
+    }
+    applyReEdit(item);
+  };
+
+  const refAssets = () => attachments.map((a) => a.type === 'data' ? a.dataUrl : a.url);
+
   const readFileAsDataURL = (file: File) => new Promise<string>((resolve, reject) => {
     const reader = new FileReader();
     reader.onload = () => resolve(String(reader.result || ''));
     reader.onerror = () => reject(reader.error || new Error('read file failed'));
     reader.readAsDataURL(file);
   });
 
   const handleAttachFiles = async (files: FileList | null) => {
     if (!files?.length) return;
     const imageFiles = Array.from(files).filter((file) => file.type.startsWith('image/'));
@@ -353,20 +387,21 @@ export default function CreateStudioPage() {
       return;
     }
     const slots = Math.max(0, maxAttachments - attachments.length);
     if (slots <= 0) {
       toast.info(`最多上传 ${maxAttachments} 张参考图`);
       return;
     }
     const picked = imageFiles.slice(0, slots);
     try {
       const data = await Promise.all(picked.map(async (file) => ({
+        type: 'data' as const,
         id: `${file.name}-${file.size}-${file.lastModified}`,
         name: file.name,
         dataUrl: await readFileAsDataURL(file),
       })));
       setAttachments((prev) => [...prev, ...data]);
       if (imageFiles.length > slots) toast.info(`已保留前 ${maxAttachments} 张参考图`);
     } catch {
       toast.error('读取图片失败');
     } finally {
       if (fileInputRef.current) fileInputRef.current.value = '';
@@ -441,21 +476,21 @@ export default function CreateStudioPage() {
                 title="生成"
               >
                 {inProgress || createImage.isPending || createVideo.isPending || createText.isPending ? <Loader2 size={18} className="animate-spin" /> : <ArrowUp size={19} />}
               </button>
             </div>
           </div>
           {attachments.length > 0 && (
             <div className="mt-3 flex flex-wrap gap-2">
               {attachments.map((item) => (
                 <div key={item.id} className="group relative h-14 w-14 overflow-hidden rounded-[12px] bg-neutral-100">
-                  <img src={item.dataUrl} alt={item.name} className="h-full w-full object-cover" />
+                  <img src={item.type === 'data' ? item.dataUrl : (item.thumbUrl ?? item.url)} alt={item.name} className="h-full w-full object-cover" />
                   <button
                     type="button"
                     onClick={() => setAttachments((prev) => prev.filter((x) => x.id !== item.id))}
                     className="absolute right-1 top-1 grid h-5 w-5 place-items-center rounded-full bg-black/60 text-white opacity-0 transition group-hover:opacity-100"
                     title="移除"
                   >
                     <X size={12} />
                   </button>
                 </div>
               ))}
@@ -533,28 +568,29 @@ export default function CreateStudioPage() {
           <div className="mx-auto grid max-w-[1500px] place-items-center rounded-[24px] border border-dashed border-neutral-200 py-14 text-neutral-400">
             <FileImage size={28} />
             <p className="mt-2 text-sm">{token ? '还没有作品，先生成一张图片吧' : '登录后会在这里显示你的作品'}</p>
           </div>
         ) : (
           <div
             className="mx-auto max-w-[1500px] columns-1 gap-3 sm:columns-2 lg:columns-3 xl:columns-4 2xl:columns-5"
             style={{ columnWidth: '220px' }}
           >
             {resultItems.map((item) => (
-              <WorkCard 
-                key={item.task_id} 
-                item={item} 
+              <WorkCard
+                key={item.task_id}
+                item={item}
                 onOpen={setPreview}
                 onUsePrompt={(p) => {
                   setPrompt(p);
                   promptRef.current?.focus();
                 }}
+                onReEdit={handleReEdit}
               />
             ))}
           </div>
         )}
       </section>
       {preview && <PreviewLightbox preview={preview} onClose={() => setPreview(null)} />}
     </div>
   );
 }
 
@@ -702,21 +738,21 @@ function HistoryActionMenu({
           >
             <Trash2 size={15} />
             删除全部
           </button>
         </div>
       )}
     </div>
   );
 }
 
-function WorkCard({ item, onOpen, onUsePrompt }: { item: GenerationTask; onOpen: (preview: { url: string; type: 'image' | 'video'; title: string }) => void; onUsePrompt?: (prompt: string) => void }) {
+function WorkCard({ item, onOpen, onUsePrompt, onReEdit }: { item: GenerationTask; onOpen: (preview: { url: string; type: 'image' | 'video'; title: string }) => void; onUsePrompt?: (prompt: string) => void; onReEdit?: (item: GenerationTask) => void }) {
   const [isExpanded, setIsExpanded] = useState(false);
   const result = item.results?.[0];
   const thumb = result?.thumb_url;
   const original = result?.url;
   const [thumbFailed, setThumbFailed] = useState(false);
   const [loadedRatio, setLoadedRatio] = useState<string | null>(null);
   const isVideo = item.kind === 'video';
   const showThumb = !!thumb && !thumbFailed;
   const declaredRatio = result?.width && result?.height ? `${result.width} / ${result.height}` : '';
   const mediaRatio = loadedRatio || declaredRatio || (isVideo ? '16 / 9' : '1 / 1');
@@ -825,20 +861,30 @@ function WorkCard({ item, onOpen, onUsePrompt }: { item: GenerationTask; onOpen:
               {onUsePrompt && (
                 <button
                   type="button"
                   onClick={() => onUsePrompt(fullPrompt)}
                   className="inline-flex items-center gap-1 rounded bg-neutral-900 px-2 py-1 text-xs text-white hover:bg-neutral-800"
                 >
                   <ArrowUpLeft size={12} />
                   使用此提示词
                 </button>
               )}
+              {onReEdit && item.kind === 'image' && item.status === 2 && item.results?.[0]?.url && (
+                <button
+                  type="button"
+                  onClick={() => onReEdit(item)}
+                  className="inline-flex items-center gap-1 rounded bg-sky-500 px-2 py-1 text-xs text-white hover:bg-sky-600"
+                >
+                  <Sparkles size={12} />
+                  二次编辑
+                </button>
+              )}
               <button
                 type="button"
                 onClick={() => setIsExpanded(false)}
                 className="ml-auto text-neutral-400 hover:text-neutral-600"
               >
                 收起
               </button>
             </div>
           </div>
         )}
